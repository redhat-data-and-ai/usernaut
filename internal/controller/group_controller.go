/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	usernautdevv1alpha1 "github.com/redhat-data-and-ai/usernaut/api/v1alpha1"
	"github.com/redhat-data-and-ai/usernaut/internal/controller/controllerutils"
	"github.com/redhat-data-and-ai/usernaut/pkg/clients"

	"github.com/redhat-data-and-ai/usernaut/pkg/clients/fivetran"
	"github.com/redhat-data-and-ai/usernaut/pkg/clients/gitlab"

	"github.com/redhat-data-and-ai/usernaut/pkg/clients/ldap"
	"github.com/redhat-data-and-ai/usernaut/pkg/common/structs"
	"github.com/redhat-data-and-ai/usernaut/pkg/config"
	"github.com/redhat-data-and-ai/usernaut/pkg/logger"
	"github.com/redhat-data-and-ai/usernaut/pkg/store"
	"github.com/redhat-data-and-ai/usernaut/pkg/utils"
	"github.com/sirupsen/logrus"
)

const (
	groupFinalizer = "operator.dataverse.redhat.com/finalizer"

	// requeueAfter is the duration after which the group controller will requeue the group for reconciliation
	// this takes care of updating users in ldap query based groups
	requeueAfter = 8 * time.Hour
)

var retryPriority = -200

// GroupReconciler reconciles a Group object
type GroupReconciler struct {
	client.Client
	Scheme            *runtime.Scheme
	AppConfig         *config.AppConfig
	Store             *store.Store
	LdapConn          ldap.LDAPClient
	WatchedNamespaces []string
	// CacheMutex prevents concurrent cache index updates during group reconciliation.
	// This shared mutex ensures that bulk read-modify-write operations on cache indexes
	// (user:groups reverse index, group members) are atomic.
	// This mutex is shared across components and passed from main.go.
	CacheMutex *sync.RWMutex
}

//nolint:lll
// +kubebuilder:rbac:groups=operator.dataverse.redhat.com,namespace=usernaut,resources=groups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=operator.dataverse.redhat.com,namespace=usernaut,resources=groups/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=operator.dataverse.redhat.com,namespace=usernaut,resources=groups/finalizers,verbs=update

func (r *GroupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = logger.WithRequestId(ctx, controller.ReconcileIDFromContext(ctx))
	log := logger.Logger(ctx).WithFields(logrus.Fields{
		"request": req.String(),
	})

	groupCR := &usernautdevv1alpha1.Group{}

	if err := r.Get(ctx, req.NamespacedName, groupCR); err != nil {
		log.WithError(err).Error("Unable to fetch Group CR")
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if groupCR.GetDeletionTimestamp() != nil {
		return ctrl.Result{}, r.handleDeletion(ctx, groupCR, log)
	}

	// Object is not being deleted, add finalizer if missing
	if !controllerutil.ContainsFinalizer(groupCR, groupFinalizer) {
		controllerutil.AddFinalizer(groupCR, groupFinalizer)
		if err := r.Update(ctx, groupCR); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Skip expensive reconciliation (LDAP, backends) when nothing changed.
	// Parent groups (with subgroup references) are never skipped — child membership
	// changes don't bump the parent's generation, so skipping would delay propagation
	// until the next periodic requeue. Leaf groups can be skipped when their
	// generation is unchanged; config changes require a force reconcile or periodic refresh.
	// requeueAfter/2 ensures periodic requeues (8h) always exceed the window and
	// trigger a full reconcile, preserving LDAP membership refresh.
	hasSubgroups := len(groupCR.Spec.Members.Groups) > 0
	if !hasSubgroups && controllerutils.ShouldSkipReconciliation(groupCR, groupCR.Status.LastAppliedGeneration,
		groupCR.Status.Conditions, usernautdevv1alpha1.GroupReadyCondition, requeueAfter/2) {
		log.Info("skipping reconciliation, generation unchanged")
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	if err := validate(req.Namespace, groupCR, r.AppConfig.ControllerConfig.SpecValidationRules); err != nil {
		log.WithError(err).Warn("spec validation failed")
		groupCR.UpdateStatusWithErrMessage(err.Error())
		if statusErr := r.Status().Update(ctx, groupCR); statusErr != nil {
			log.WithError(statusErr).Error("error updating status after spec validation failure")
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, nil
	}

	// set owner reference to the group CR
	if err := r.setOwnerReference(ctx, groupCR, log); err != nil {
		log.WithError(err).Error("error setting owner reference")
		return ctrl.Result{}, err
	}

	// set the group status as waiting
	groupCR.SetWaiting()
	if err := r.Status().Update(ctx, groupCR); err != nil {
		log.WithError(err).Error("error updating the status")
		return ctrl.Result{}, err
	}

	log = logger.Logger(ctx).WithFields(logrus.Fields{
		"request":        req.String(),
		"group":          groupCR.Spec.GroupName,
		"has_ldap_query": groupCR.Spec.Members.LDAPQuery != nil,
		"members":        len(groupCR.Spec.Members.Users),
		"groups":         groupCR.Spec.Members.Groups,
	})

	var ldapResult *LDAPFetchResult
	if !hasMembershipSource(groupCR.Spec.Members) {
		log.Info("no membership source configured; using an empty member list")
		groupCR.SetMissingSubGroups(nil)
		ldapResult = emptyLDAPResult()
	} else {
		resolved, result, err := r.resolveMembers(ctx, req, groupCR, log)
		if resolved == nil {
			return result, err
		}
		ldapResult = resolved
	}

	log.WithField("member_count", len(ldapResult.Members)).Info("syncing backends")
	backendErrors := r.processAllBackends(ctx, groupCR, ldapResult, log)

	// Only update cache indexes if ALL backends succeeded (all-or-nothing)
	if len(backendErrors) == 0 {
		log.Info("All backends succeeded, updating cache indexes")
		if err := r.updateCacheIndexes(ctx, groupCR.Spec.GroupName, ldapResult, log); err != nil {
			log.WithError(err).Error("error updating cache indexes")
		}
	} else {
		log.Warn("Backend errors detected, skipping cache index updates (all-or-nothing)")
	}

	// RemoveForceReconcileLabel updates the API object and refreshes groupCR,
	// which drops in-memory status. Keep the resolved missing-group list.
	missingSubGroups := append([]string(nil), groupCR.Status.MissingSubGroups...)
	if removeErr := controllerutils.RemoveForceReconcileLabel(ctx, r.Client, groupCR); removeErr != nil {
		log.WithError(removeErr).Error("Failed to remove force reconcile label")
		return ctrl.Result{Priority: &retryPriority}, removeErr
	}
	groupCR.SetMissingSubGroups(missingSubGroups)
	groupCR.Status.ReconciledUsers = ldapResult.Members

	// Update status and handle errors
	if err := r.updateStatusAndHandleErrors(ctx, groupCR, backendErrors, log); err != nil {
		return ctrl.Result{Priority: &retryPriority}, err
	}

	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func hasMembershipSource(m usernautdevv1alpha1.Members) bool {
	return len(m.Users) > 0 || len(m.Groups) > 0 || m.LDAPQuery != nil
}

func emptyLDAPResult() *LDAPFetchResult {
	return &LDAPFetchResult{
		UserData:       map[string]*structs.LDAPUser{},
		Members:        []string{},
		PersonMembers:  []string{},
		CurrentMembers: []string{},
	}
}

// resolveMembers resolves users from users, child groups, and ldap_query.
func (r *GroupReconciler) resolveMembers(
	ctx context.Context,
	req ctrl.Request,
	groupCR *usernautdevv1alpha1.Group,
	log *logrus.Entry,
) (*LDAPFetchResult, ctrl.Result, error) {
	queryMembers := []string{}
	if groupCR.Spec.Members.LDAPQuery != nil {
		includeIndirectReports := groupCR.Spec.Members.LDAPQuery.Options != nil && groupCR.Spec.Members.LDAPQuery.Options.IncludeIndirectReports
		includeManager := groupCR.Spec.Members.LDAPQuery.Options != nil && groupCR.Spec.Members.LDAPQuery.Options.IncludeManager
		var err error
		queryMembers, err = r.fetchQueryMembers(ctx, groupCR.Spec.Members.LDAPQuery, includeIndirectReports)
		if err != nil {
			log.WithError(err).Error("error fetching query members")
			return nil, ctrl.Result{Priority: &retryPriority}, err
		}
		if includeManager {
			queryString, err := r.LdapConn.BuildLDAPQueryFromSpecForIncludeManager(ctx, groupCR.Spec.Members.LDAPQuery)
			if err != nil {
				log.WithError(err).Error("failed to build ldap query from spec for include manager")
				return nil, ctrl.Result{Priority: &retryPriority}, err
			}

			log.WithField("query_string", queryString).Info("query string built successfully for include manager")
			managers, err := r.getQueryMembersWithRetry(ctx, queryString)
			if err != nil {
				log.WithError(err).Error("failed to fetch users from LDAP using the query after retries")
				return nil, ctrl.Result{Priority: &retryPriority}, err
			}

			queryMembers = append(queryMembers, managers...)
		}
		log.WithField("query_members_count", len(queryMembers)).Info("query members fetched successfully")
	}

	visitedGroups := make(map[string]struct{})
	var missingGroups []string
	allDeclaredMembers, err := r.fetchUniqueGroupMembers(ctx, req.Name, groupCR.Namespace, visitedGroups, &missingGroups, log)
	if err != nil {
		log.WithError(err).Error("error fetching unique group members")
		groupCR.UpdateStatusWithErrMessage(err.Error())
		if statusErr := r.Status().Update(ctx, groupCR); statusErr != nil {
			log.WithError(statusErr).Error("error updating status after error fetching unique group members")
			return nil, ctrl.Result{}, statusErr
		}
		return nil, ctrl.Result{Priority: &retryPriority}, err
	}

	groupCR.SetMissingSubGroups(missingGroups)
	uniqueMembers := r.deduplicateMembers(append(allDeclaredMembers, queryMembers...))

	if len(uniqueMembers) == 0 {
		if len(missingGroups) > 0 {
			// A child Group was not found, so this empty list is incomplete.
			log.Info("no members to reconcile due to missing sub-groups, skipping backend reconciliation")
			groupCR.UpdateStatus(false)
			if statusErr := r.Status().Update(ctx, groupCR); statusErr != nil {
				log.WithError(statusErr).Error("error updating status after no members to reconcile")
				return nil, ctrl.Result{}, statusErr
			}
			return nil, ctrl.Result{RequeueAfter: 1 * time.Hour}, nil
		}
		// Every source was read and resolved to nobody.
		log.Info("membership source resolved to no users; using an empty member list")
		return emptyLDAPResult(), ctrl.Result{}, nil
	}

	log.Info("fetching LDAP data for the users in the group")
	allowSA := r.AppConfig.ControllerConfig.SpecValidationRules[req.Namespace].Group.AllowServiceAccounts
	includeServiceAccounts := slices.ContainsFunc(groupCR.Spec.Backends, func(b usernautdevv1alpha1.Backend) bool {
		return b.Type == "rover" && allowSA
	})
	ldapResult, err := r.fetchLDAPData(ctx, uniqueMembers, includeServiceAccounts, log)
	if err != nil {
		log.WithError(err).Error("LDAP bulk fetch failed; skipping backends until retry")
		return nil, ctrl.Result{Priority: &retryPriority}, err
	}
	if len(ldapResult.IgnoredServiceAccounts) > 0 {
		log.WithField("users", strings.Join(ldapResult.IgnoredServiceAccounts, ",")).
			WithField("include_service_accounts", includeServiceAccounts).
			Warn("ignoring service accounts")
	}
	log.WithField("unique_members", len(ldapResult.Members)).Info("unique members to be reconciled")
	return ldapResult, ctrl.Result{}, nil
}

// LDAPFetchResult contains the results of LDAP data fetching
type LDAPFetchResult struct {
	UserData               map[string]*structs.LDAPUser
	Members                []string // requested IDs accepted by at least one backend
	PersonMembers          []string // requested IDs for backends that do not support service accounts
	IgnoredServiceAccounts []string // service-account IDs excluded from Members
	CurrentMembers         []string // emails of users with valid LDAP data
	ActiveUserList         []string // UIDs of active users
}

// fetchQueryMembers runs the LDAP query and, when the query has a manager filter and
// indirect reports are enabled, expands each manager's direct and indirect reports
// to the query members.
func (r *GroupReconciler) fetchQueryMembers(ctx context.Context, query *usernautdevv1alpha1.LDAPQuery, includeIndirectReports bool) ([]string, error) {
	log := logger.Logger(ctx).WithField("fetching query members", query)

	log.WithField("ldap_query", query).Info("building query string from YAML")

	queryString, err := r.LdapConn.BuildLDAPQueryFromSpec(ctx, query)
	if err != nil {
		log.WithError(err).Error("failed to build ldap query from spec")
		return nil, err
	}

	log.WithField("query_string", queryString).Info("query string built successfully")
	queryMembers, err := r.getQueryMembersWithRetry(ctx, queryString)
	if err != nil {
		log.WithError(err).Error("failed to fetch users from LDAP using the query after retries")
		return nil, err
	}

	log.WithField("query_members_count", len(queryMembers)).Info("query members fetched successfully")

	if !includeIndirectReports {
		log.Info("no indirect reports to fetch")
		return r.deduplicateMembers(queryMembers), nil
	}

	log.Info("has manager filter, fetching indirect reports")

	for _, managerUID := range extractManagerUIDsFromQuery(query, "equals") {
		reports, err := r.fetchDirectAndIndirectManagersForManager(ctx, managerUID)
		if err != nil {
			log.WithError(err).WithField("manager", managerUID).Error("error fetching manager reports")
			return nil, err
		}
		log.WithField("manager", managerUID).WithField("reports", len(reports)).Info("reports fetched successfully")

		for _, report := range reports {
			nestedQuery := usernautdevv1alpha1.LDAPQuery{
				Operator: query.Operator,
				Filters:  replaceManagerInFilters(query.Filters, map[string]string{managerUID: report}),
				Options:  query.Options,
			}

			queryString, err := r.LdapConn.BuildLDAPQueryFromSpec(ctx, &nestedQuery)
			if err != nil {
				log.WithError(err).Error("failed to build ldap query from spec")
				return nil, err
			}

			nestedMembers, err := r.getQueryMembersWithRetry(ctx, queryString)
			if err != nil {
				log.WithError(err).WithField("manager", report).Error("error fetching indirect reports")
				continue
			}
			if len(nestedMembers) > 0 {
				log.WithField("manager", report).WithField("reports", nestedMembers).Info("reports found")
				queryMembers = append(queryMembers, nestedMembers...)
			}
		}
	}

	return r.deduplicateMembers(queryMembers), nil
}

// fetchDirectAndIndirectManagersForManager walks the reporting tree under managerUID using
// a manager-only filter at each level and returns the combined direct and indirect manager reports.
func (r *GroupReconciler) fetchDirectAndIndirectManagersForManager(ctx context.Context, managerUID string) ([]string, error) {
	log := logger.Logger(ctx).WithFields(logrus.Fields{
		"manager": managerUID,
	})

	directReports, err := r.fetchQueryMembersForManagers(ctx, managerUID)
	if err != nil {
		return nil, err
	}
	if len(directReports) == 0 {
		return []string{}, nil
	}

	seen := map[string]struct{}{managerUID: {}}
	allReports := make([]string, 0)
	queue := make([]string, 0, len(directReports))
	queue = append(queue, directReports...)

	for len(queue) > 0 {
		member := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if _, exists := seen[member]; exists {
			continue
		}
		seen[member] = struct{}{}

		nestedReports, err := r.fetchQueryMembersForManagers(ctx, member)
		if err != nil {
			log.WithError(err).WithField("member", member).Error("error fetching nested manager reports")
			return nil, err
		}

		isManager := len(nestedReports) > 0
		if isManager {
			allReports = append(allReports, member)
			queue = append(queue, nestedReports...)
		}
	}

	return r.deduplicateMembers(allReports), nil
}

// fetchManagerOnlyQueryMembers builds and runs an LDAP query with only a manager equals filter.
func (r *GroupReconciler) fetchQueryMembersForManagers(ctx context.Context, managerUID string) ([]string, error) {
	managerOnlyQuery := &usernautdevv1alpha1.LDAPQuery{
		Operator: "and",
		Filters: []usernautdevv1alpha1.LDAPFilter{
			{
				Key:      "manager",
				Criteria: "equals",
				Value:    managerUID,
			},
		},
	}

	queryString, err := r.LdapConn.BuildLDAPQueryFromSpec(ctx, managerOnlyQuery)
	if err != nil {
		return nil, err
	}
	return r.getQueryMembersWithRetry(ctx, queryString)
}

// getQueryMembersWithRetry runs GetQueryMembers with a short retry loop for transient failures.
func (r *GroupReconciler) getQueryMembersWithRetry(ctx context.Context, queryString string) ([]string, error) {
	log := logger.Logger(ctx).WithField("query_string", queryString)
	var (
		members []string
		err     error
	)
	for attempt := 1; attempt <= 3; attempt++ {
		members, err = r.LdapConn.GetQueryMembers(ctx, queryString)
		if err == nil {
			return members, nil
		}
		log.WithError(err).WithField("attempt", attempt).Warn("error fetching users from LDAP using the query")
		if attempt == 3 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("fetching LDAP query members after 3 attempts: %w", err)
}

// replaceManagerInFilters returns a copy of filters where manager filter values listed as
// keys in replacements are swapped for their mapped values
// ({managerToBeReplaced: withReplacement}). Duplicate manager filters with the same
// criteria and value after replacement are collapsed to a single entry.
func replaceManagerInFilters(filters []usernautdevv1alpha1.LDAPFilter, replacements map[string]string) []usernautdevv1alpha1.LDAPFilter {
	if len(filters) == 0 {
		return []usernautdevv1alpha1.LDAPFilter{}
	}
	result := make([]usernautdevv1alpha1.LDAPFilter, 0, len(filters))
	for _, filter := range filters {
		if filter.LDAPQuery != nil {
			nested := replaceManagerInQuery(filter.LDAPQuery, replacements)
			result = append(result, usernautdevv1alpha1.LDAPFilter{
				LDAPQuery: nested,
			})
			continue
		}

		value := filter.Value
		criteria := strings.ToLower(strings.TrimSpace(filter.Criteria))

		if strings.EqualFold(strings.TrimSpace(filter.Key), "manager") && criteria == "equals" {
			if replacementValue, ok := replacements[value]; ok {
				value = replacementValue
			}
		}

		result = append(result, usernautdevv1alpha1.LDAPFilter{
			Key:      filter.Key,
			Criteria: filter.Criteria,
			Value:    value,
		})
	}
	return result
}

func replaceManagerInQuery(query *usernautdevv1alpha1.LDAPQuery, replacements map[string]string) *usernautdevv1alpha1.LDAPQuery {
	if query == nil {
		return nil
	}
	return &usernautdevv1alpha1.LDAPQuery{
		Operator: query.Operator,
		Filters:  replaceManagerInFilters(query.Filters, replacements),
		Options:  query.Options,
	}
}

func filtersHaveManager(filters []usernautdevv1alpha1.LDAPFilter) bool {
	for _, filter := range filters {
		if strings.EqualFold(strings.TrimSpace(filter.Key), "manager") {
			return true
		}
		if filter.LDAPQuery != nil && queryHasManagerFilter(filter.LDAPQuery) {
			return true
		}
	}
	return false
}

// queryHasManagerFilter reports whether a manager filter exists anywhere in the query tree.
func queryHasManagerFilter(query *usernautdevv1alpha1.LDAPQuery) bool {
	if query == nil {
		return false
	}
	return filtersHaveManager(query.Filters)
}

// extractManagerUIDsFromQuery returns unique manager UIDs referenced anywhere in the query tree.
func extractManagerUIDsFromQuery(query *usernautdevv1alpha1.LDAPQuery, criteria string) []string {
	if query == nil {
		return []string{}
	}
	seen := make(map[string]struct{})
	result := []string{}
	collectManagerUIDsFromFilters(query.Filters, seen, &result, criteria)
	return result
}

func collectManagerUIDsFromFilters(filters []usernautdevv1alpha1.LDAPFilter, seen map[string]struct{}, result *[]string, criteria string) {
	for _, filter := range filters {
		if filter.LDAPQuery != nil {
			collectManagerUIDsFromFilters(filter.LDAPQuery.Filters, seen, result, criteria)
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(filter.Key), "manager") {
			continue
		}

		if !strings.EqualFold(strings.TrimSpace(filter.Criteria), criteria) {
			continue
		}

		uid := filter.Value
		if uid == "" {
			continue
		}
		if _, ok := seen[uid]; ok {
			continue
		}
		seen[uid] = struct{}{}
		*result = append(*result, uid)
	}
}

// fetchLDAPData fetches and classifies members once for backend reconciliation and logging.
// This function does NOT update any cache indexes - it only fetches data.
// If the bulk LDAP client returns an error (e.g. server timeout), the entire reconcile
// should fail so members are not misclassified as missing from LDAP.
func (r *GroupReconciler) fetchLDAPData(
	ctx context.Context,
	uniqueMembers []string,
	includeServiceAccounts bool,
	log *logrus.Entry,
) (*LDAPFetchResult, error) {
	result := &LDAPFetchResult{UserData: make(map[string]*structs.LDAPUser, len(uniqueMembers))}

	uniqueUIDs := make(map[string]bool)
	currentMembers := make([]string, 0, len(uniqueMembers))

	log.WithField("member_count", len(uniqueMembers)).Info("fetching LDAP data in bulk")

	bulkData, err := r.LdapConn.GetBulkUserLDAPData(ctx, uniqueMembers)
	if err != nil {
		log.WithError(err).Error("error fetching bulk LDAP data")
		return nil, fmt.Errorf("get bulk LDAP user data: %w", err)
	}
	if bulkData == nil {
		bulkData = make(map[string]map[string]interface{})
	}

	for _, user := range uniqueMembers {
		userData, ok := bulkData[user]
		if !ok {
			log.WithField("user", user).Warn("user not found in LDAP, skipping")
			continue
		}

		ldapUser := &structs.LDAPUser{}
		if err := utils.MapToStruct(userData, ldapUser); err != nil {
			log.WithField("user", user).WithError(err).Error("error converting LDAP user data to struct")
			continue
		}

		result.UserData[user] = ldapUser
		if ldapUser.ServiceAccount {
			if !includeServiceAccounts {
				result.IgnoredServiceAccounts = append(result.IgnoredServiceAccounts, user)
				continue
			}
		} else {
			result.PersonMembers = append(result.PersonMembers, user)
		}
		result.Members = append(result.Members, user)

		if !uniqueUIDs[ldapUser.GetUID()] {
			uniqueUIDs[ldapUser.GetUID()] = true
		}

		currentMembers = append(currentMembers, ldapUser.GetEmail())
	}

	activeUserList := make([]string, 0, len(uniqueUIDs))
	for uid, isActive := range uniqueUIDs {
		if isActive {
			activeUserList = append(activeUserList, uid)
		}
	}

	result.CurrentMembers = currentMembers
	result.ActiveUserList = activeUserList
	return result, nil
}

// updateCacheIndexes updates all cache indexes after successful backend reconciliation
// This includes: user:groups reverse index, group members, and user list
// Returns an error if critical cache updates fail
func (r *GroupReconciler) updateCacheIndexes(
	ctx context.Context,
	groupName string,
	ldapResult *LDAPFetchResult,
	log *logrus.Entry,
) error {
	var errors []error

	// Get previous members of this group (for removal detection)
	previousMembers, err := r.Store.Group.GetMembers(ctx, groupName)
	if err != nil {
		log.WithError(err).Warn("error fetching previous group members, assuming empty")
		previousMembers = []string{}
	}
	previousMembersSet := make(map[string]struct{}, len(previousMembers))
	for _, email := range previousMembers {
		previousMembersSet[email] = struct{}{}
	}

	// Build current members set for comparison
	currentMembersSet := make(map[string]struct{}, len(ldapResult.CurrentMembers))
	for _, email := range ldapResult.CurrentMembers {
		currentMembersSet[email] = struct{}{}
	}

	// Update user:groups reverse index - add this group to each current member's group list
	// Per-operation locking: each AddGroup/RemoveGroup is a read-modify-write on a per-user key.
	// Locking per-call (~1ms each) instead of batching allows concurrent reconciles to interleave,
	// which is critical at high concurrency (30-50 workers with 2k CRs).
	for _, email := range ldapResult.CurrentMembers {
		r.CacheMutex.Lock()
		err := r.Store.UserGroups.AddGroup(ctx, email, groupName)
		r.CacheMutex.Unlock()
		if err != nil {
			log.WithError(err).WithField("user", logger.MaskEmail(email)).Error("error updating user groups index")
			errors = append(errors, fmt.Errorf("failed to add group %s to user %s: %w", groupName, email, err))
		}
	}

	// Find users who were removed from the group (previous - current)
	for email := range previousMembersSet {
		if _, stillMember := currentMembersSet[email]; !stillMember {
			log.WithField("user", logger.MaskEmail(email)).WithField("group", groupName).Info("removing group from user's group list")
			r.CacheMutex.Lock()
			err := r.Store.UserGroups.RemoveGroup(ctx, email, groupName)
			r.CacheMutex.Unlock()
			if err != nil {
				log.WithError(err).WithField("user", logger.MaskEmail(email)).Error("error removing group from user's groups index")
				errors = append(errors, fmt.Errorf("failed to remove group %s from user %s: %w", groupName, email, err))
			}
		}
	}

	// Update group members in consolidated store
	r.CacheMutex.Lock()
	err = r.Store.Group.SetMembers(ctx, groupName, ldapResult.CurrentMembers)
	r.CacheMutex.Unlock()
	if err != nil {
		log.WithError(err).Error("error updating group members")
		return fmt.Errorf("failed to update group members for %s: %w", groupName, err)
	}

	// Return combined errors if any user group index updates failed
	if len(errors) > 0 {
		return fmt.Errorf("cache index update completed with %d errors: %v", len(errors), errors)
	}

	return nil
}

// processAllBackends handles processing of all backends in the group CR
func (r *GroupReconciler) processAllBackends(
	ctx context.Context,
	groupCR *usernautdevv1alpha1.Group,
	ldapResult *LDAPFetchResult,
	log *logrus.Entry,
) map[string]map[string]string {
	backendErrors := make(map[string]map[string]string, 0)

	// Create a map of valid backends for validation
	validBackends := make(map[string]bool)
	for _, backend := range groupCR.Spec.Backends {
		validBackends[backend.Name+"_"+backend.Type] = true
	}

	// Group Params by backend name for direct lookup.
	groupParamsByBackend := make(map[string]structs.TeamParams)
	for _, param := range groupCR.Spec.GroupParams {
		backendKey := param.Name + "_" + param.Backend
		if !validBackends[backendKey] {
			if _, ok := backendErrors[param.Backend]; !ok {
				backendErrors[param.Backend] = make(map[string]string)
			}
			backendErrors[param.Backend][param.Name] = fmt.Errorf(
				"group param refers to non-existent backend: %s/%s",
				param.Backend, param.Name).Error()
			continue
		}
		if param.Property == "" {
			if _, ok := backendErrors[param.Backend]; !ok {
				backendErrors[param.Backend] = make(map[string]string)
			}
			backendErrors[param.Backend][param.Name] = fmt.Errorf(
				"group param property is empty for backend: %s/%s",
				param.Backend, param.Name).Error()
			continue
		} else {
			groupParamsByBackend[backendKey] = structs.TeamParams{
				Property: param.Property,
				Value:    param.Value,
			}
		}
	}

	for _, backend := range groupCR.Spec.Backends {
		backendLogger := log.WithFields(logrus.Fields{
			"backend":      backend.Name,
			"backend_type": backend.Type,
		})
		backendKey := backend.Name + "_" + backend.Type
		backendGroupParams := groupParamsByBackend[backendKey]
		// By default, all backends, we only need to include users, not service accounts
		members := ldapResult.PersonMembers

		// Rover backend supports service accounts, so we need to include them in the members list
		if backend.Type == "rover" {
			members = ldapResult.Members
		}

		if err := r.processSingleBackend(ctx, groupCR, backend, members,
			backendLogger, ldapResult.UserData, backendGroupParams); err != nil {
			backendLogger.WithError(err).Error("error processing backend")
			if _, ok := backendErrors[backend.Type]; !ok {
				backendErrors[backend.Type] = make(map[string]string)
			}
			backendErrors[backend.Type][backend.Name] = err.Error()
		}
	}

	return backendErrors
}

// processSingleBackend handles processing of a single backend
func (r *GroupReconciler) processSingleBackend(ctx context.Context,
	groupCR *usernautdevv1alpha1.Group,
	backend usernautdevv1alpha1.Backend,
	uniqueMembers []string,
	backendLogger *logrus.Entry,
	allLdapUserData map[string]*structs.LDAPUser,
	backendGroupParams structs.TeamParams,
) error {
	// Create backend client
	backendClient, err := clients.New(backend.Name, backend.Type, r.AppConfig.BackendMap)
	if err != nil {
		backendLogger.WithError(err).Error("error creating backend client")
		return err
	}
	backendLogger.Debug("created backend client successfully")

	isLdapSync, err := r.setupLdapSync(
		backend.Type, backend.Name, backendClient, groupCR.Spec.GroupName, groupCR.Spec.Backends, backendLogger,
	)
	if err != nil {
		backendLogger.Errorf("failed to setup ldap sync for %s: %v", backend.Type, err)
		return err
	}
	if !isLdapSync {
		backendLogger.Infof("ldap sync is not setup for %s backend", backend.Type)
	}

	// Fetch or create team
	backendParams := &structs.BackendParams{
		Name: backend.Name,
		Type: backend.Type,
	}
	teamID, err := r.fetchOrCreateTeam(ctx, groupCR.Spec.GroupName, backendClient, backendParams, backendLogger)
	if err != nil {
		backendLogger.WithError(err).Error("error fetching or creating team")
		return err
	}
	backendLogger.WithField("team_id", teamID).Info("fetched or created team successfully")

	// Independent reconciliation of Group Params for each backend
	if backendGroupParams.Property != "" {
		err = backendClient.ReconcileGroupParams(ctx, teamID, backendGroupParams)
		if err != nil {
			backendLogger.WithError(err).Error("error reconciling group params")
			return err
		}
		backendLogger.Info("successfully reconciled group params")
	}

	// Create users in backend and cache
	if err := r.createUsersInBackendAndCache(ctx, uniqueMembers, backend.Name, backend.Type, backendClient, backendLogger, allLdapUserData); err != nil {
		backendLogger.WithError(err).Error("error creating users in backend and cache")
		return err
	}
	backendLogger.Info("created users in backend and cache successfully")

	// Fetch existing team members
	members, err := backendClient.FetchTeamMembersByTeamID(ctx, teamID)
	if err != nil {
		backendLogger.WithError(err).Error("error fetching team members")
		return err
	}
	backendLogger.WithField("team_members_count", len(members)).Info("fetched team members successfully")

	// Process users (determine who to add/remove)
	usersToAdd, usersToRemove, err := r.processUsers(ctx, uniqueMembers, members, backend.Name, backend.Type, backendLogger, allLdapUserData)
	if err != nil {
		backendLogger.WithError(err).Error("error processing users")
		return err
	}

	userIDsToAdd, err := backendClient.FetchUserIDListByEmail(ctx, usersToAdd)
	if err != nil {
		backendLogger.WithError(err).Error("error fetching user IDs by email")
		return err
	}

	// Add users to team if needed
	if !isLdapSync {
		if len(usersToAdd) > 0 {
			backendLogger.WithField("user_count", len(usersToAdd)).Info("Adding users to the team")
			if err := backendClient.AddUserToTeam(ctx, teamID, userIDsToAdd); err != nil {
				backendLogger.WithError(err).Error("error while adding users to the team")
				return err
			}
			backendLogger.WithField("num_users_to_add", len(usersToAdd)).Info("added users to team successfully")
		}

		// Remove users from team if needed
		if len(usersToRemove) > 0 {
			backendLogger.WithField("user_count", len(usersToRemove)).Info("removing users from a team")
			if err := backendClient.RemoveUserFromTeam(ctx, teamID, usersToRemove); err != nil {
				backendLogger.WithError(err).Error("error while removing users from the team")
				return err
			}
			backendLogger.WithField("num_users_to_remove", len(usersToRemove)).Info("removed users from team successfully")
		}
	}

	backendLogger.Info("successfully processed backend")

	return nil
}

// updateStatusAndHandleErrors updates the CR status and handles any backend errors
func (r *GroupReconciler) updateStatusAndHandleErrors(ctx context.Context,
	groupCR *usernautdevv1alpha1.Group,
	backendErrors map[string]map[string]string,
	log *logrus.Entry) error {
	backendStatus := make([]usernautdevv1alpha1.BackendStatus, 0, len(groupCR.Spec.Backends))

	// Build status for each backend
	for _, backend := range groupCR.Spec.Backends {
		status := usernautdevv1alpha1.BackendStatus{
			Name: backend.Name,
			Type: backend.Type,
		}
		if typeMap, ok := backendErrors[backend.Type]; ok {
			if msg, found := typeMap[backend.Name]; found {
				status.Status = false
				status.Message = msg
			} else {
				status.Status = true
				status.Message = "Successful"
			}
		} else {
			status.Status = true
			status.Message = "Successful"
		}
		backendStatus = append(backendStatus, status)
	}

	// Update CR status
	groupCR.Status.BackendsStatus = backendStatus
	groupCR.UpdateStatus(false)
	hasErrors := false
	for _, m := range backendErrors {
		if len(m) > 0 {
			hasErrors = true
			break
		}
	}
	if hasErrors {
		groupCR.UpdateStatus(true)
	}
	if updateStatusErr := r.Status().Update(ctx, groupCR); updateStatusErr != nil {
		log.WithError(updateStatusErr).Error("error while updating final status")
		return updateStatusErr
	}

	// Return error if any backends failed
	if hasErrors {
		return errors.New("failed to reconcile all backends")
	}

	return nil
}

// handleDeletion processes the deletion of a Group CR and its finalizer
func (r *GroupReconciler) handleDeletion(ctx context.Context, groupCR *usernautdevv1alpha1.Group, log *logrus.Entry) error {
	if controllerutil.ContainsFinalizer(groupCR, groupFinalizer) {
		// Clean up user:groups reverse index for all members of this group
		// Per-operation locking is handled inside cleanupUserGroupsIndex
		r.cleanupUserGroupsIndex(ctx, groupCR.Spec.GroupName, log)

		if err := r.deleteBackendsTeam(ctx, groupCR, log); err != nil {
			return err
		}

		controllerutil.RemoveFinalizer(groupCR, groupFinalizer)
		if err := r.Update(ctx, groupCR); err != nil {
			log.WithError(err).Error("error while updating group CR")
			return err
		}
	}
	return nil
}

// cleanupUserGroupsIndex removes the group from all members' user:groups index
// NOTE: This does NOT delete the group entry - that happens in deleteBackendsTeam
func (r *GroupReconciler) cleanupUserGroupsIndex(ctx context.Context, groupName string, log *logrus.Entry) {
	// Get all members of the group
	members, err := r.Store.Group.GetMembers(ctx, groupName)
	if err != nil {
		log.WithError(err).Warn("error fetching group members for cleanup")
		return // Nothing to clean up
	}

	// Remove the group from each member's user:groups index
	// Per-operation locking: RemoveGroup is a read-modify-write on a per-user key
	for _, email := range members {
		log.WithFields(logrus.Fields{
			"user":  logger.MaskEmail(email),
			"group": groupName,
		}).Info("removing group from user's group list during deletion")
		r.CacheMutex.Lock()
		err = r.Store.UserGroups.RemoveGroup(ctx, email, groupName)
		r.CacheMutex.Unlock()
		if err != nil {
			log.WithError(err).WithField("user", logger.MaskEmail(email)).Error("error removing group from user's groups index during deletion")
		}
	}

	log.WithField("group", groupName).Info("cleaned up user groups index successfully")
}

func (r *GroupReconciler) deleteBackendsTeam(ctx context.Context, groupCR *usernautdevv1alpha1.Group, log *logrus.Entry) error {
	log.Info("Finalizer: starting Backends team deletion cleanup")
	groupName := groupCR.Spec.GroupName

	for _, backend := range groupCR.Spec.Backends {
		transformedGroupName, err := utils.GetTransformedGroupName(r.AppConfig, backend.Type, groupName)
		if err != nil {
			log.WithError(err).Error("Finalizer: Error in transforming group name, skipping TeamStore cleanup")
			continue
		}

		backendLoggerInfo := log.WithFields(logrus.Fields{
			"group_name":             groupName,
			"transformed_group_name": transformedGroupName,
			"backend":                backend.Name,
			"backend_type":           backend.Type,
		})
		backendLoggerInfo.Info("Finalizer: Deleting team from backend")

		backendClient, err := clients.New(backend.Name, backend.Type, r.AppConfig.BackendMap)
		if err != nil {
			backendLoggerInfo.WithError(err).Errorf("Finalizer: error creating client for backend %s", backend.Name)
			return err
		}

		// Get team ID from consolidated group store (using original group name)
		teamID, err := r.Store.Group.GetBackendID(ctx, groupName, backend.Name, backend.Type)
		if err != nil {
			backendLoggerInfo.WithError(err).Error("Finalizer: error fetching team details from cache")
			return err
		}

		if teamID != "" {
			backendLoggerInfo.Infof("Finalizer: Deleting team with (ID: %s) from Backend %s", teamID, backend.Type)
			if err := backendClient.DeleteTeamByID(ctx, teamID); err != nil {
				backendLoggerInfo.WithError(err).Error("Finalizer: failed to delete team from the backend")
				return err
			}
			backendLoggerInfo.Infof("Finalizer: Successfully deleted team with id '%s' from Backend %s", teamID, backend.Type)
		}

		// Delete team entry from TeamStore (used for preload lookups)
		if err := r.Store.Team.Delete(ctx, transformedGroupName); err != nil {
			backendLoggerInfo.WithError(err).Warn("Finalizer: failed to delete team from TeamStore cache")
			// Continue processing - TeamStore is secondary cache
		}
	}

	// Delete the entire group entry from cache (includes all backends and members)
	if err := r.Store.Group.Delete(ctx, groupName); err != nil {
		log.WithError(err).Error("Finalizer: failed to delete group from cache")
		return err
	}
	log.WithField("group", groupName).Info("Finalizer: Successfully deleted group from cache")

	return nil
}

func (r *GroupReconciler) processUsers(ctx context.Context,
	groupUsers []string,
	existingTeamMembers map[string]*structs.User,
	backendName, backendType string,
	backendLogger *logrus.Entry,
	allLdapUserData map[string]*structs.LDAPUser) ([]*structs.User, []string, error) {

	usersToSync := make(map[string]*structs.User, 0)
	usersToAdd := make([]*structs.User, 0)
	usersToRemove := make([]string, 0)

	backendKey := backendName + "_" + backendType
	// Store this backend's live team member ID when it differs from the cached ID.
	// A missing backend key is created for the team member.
	for _, member := range existingTeamMembers {
		email := strings.ToLower(member.GetEmail())
		updatedID := strings.ToLower(member.GetID())
		if email == "" || updatedID == "" {
			continue
		}
		backends, cacheErr := r.Store.User.GetBackends(ctx, email)
		if cacheErr != nil {
			backendLogger.WithField("user", logger.MaskEmail(email)).WithError(cacheErr).Error(
				"error fetching user details from cache")
			return nil, nil, cacheErr
		}
		previousID := backends[backendKey]
		if previousID != updatedID {
			r.CacheMutex.Lock()
			cacheErr = r.Store.User.SetBackend(ctx, email, backendKey, updatedID)
			r.CacheMutex.Unlock()
			if cacheErr != nil {
				backendLogger.WithField("user", logger.MaskEmail(email)).WithError(cacheErr).Error(
					"error updating user details in cache from group member email")
				return nil, nil, cacheErr
			}
			backendLogger.WithFields(logrus.Fields{
				"user":       logger.MaskEmail(email),
				"previousID": previousID,
				"newID":      updatedID,
			}).Info("updated stale SCIM ID with updated user details in cache")
		}

	}

	for _, user := range groupUsers {
		userDetails := allLdapUserData[user]
		if userDetails == nil {
			backendLogger.WithField("user", user).Warn("user not found in LDAP data, skipping processing for this user")

			// we need to check if the user is already in the existing team members
			if _, exists := existingTeamMembers[user]; exists {
				backendLogger.WithField("user", user).Warn("user not found in LDAP but exists in backend team, marking for removal")
				usersToRemove = append(usersToRemove, user)
			}
			continue
		}

		// Get user backends from cache
		userBackends, err := r.Store.User.GetBackends(ctx, userDetails.GetEmail())
		if err != nil {
			backendLogger.WithError(err).Error("error fetching user details from cache")
			return nil, nil, err
		}

		userID := userBackends[backendKey]
		if userID == "" {
			backendLogger.WithField("user", user).Warn("user ID not found in cache, will create user in backend")
			return nil, nil, errors.New("user ID not found in cache")
		}

		usersToSync[userID] = &structs.User{
			ID:    userID,
			Email: userDetails.GetEmail(),
		}

	}

	// process existing team members to find users to remove
	for memberID := range existingTeamMembers {
		if _, keep := usersToSync[memberID]; !keep {
			usersToRemove = append(usersToRemove, memberID)
		}
	}

	// process group users to find users to add
	// if user is not present in existing team members, then add the user to the team
	for _, member := range usersToSync {
		if member == nil {
			continue
		}
		if _, exists := existingTeamMembers[member.GetID()]; !exists {
			usersToAdd = append(usersToAdd, member)
		}
	}

	return usersToAdd, usersToRemove, nil
}

func (r *GroupReconciler) createUsersInBackendAndCache(ctx context.Context,
	users []string,
	backendName, backendType string,
	backendClient clients.Client,
	backendLogger *logrus.Entry,
	allLdapUserData map[string]*structs.LDAPUser) error {

	backendKey := backendName + "_" + backendType

	var errs []error
	for _, user := range users {
		userDetails := allLdapUserData[user]
		if userDetails == nil {
			backendLogger.WithField("user", user).Warn("user not found in LDAP data, skipping user creation")
			continue
		}

		// Get user backends from cache
		userBackends, err := r.Store.User.GetBackends(ctx, userDetails.GetEmail())
		if err != nil {
			backendLogger.WithField("user", user).WithError(err).Error("error fetching user details from cache")
			errs = append(errs, err)
			continue
		}

		// Check if user already has ID for this backend
		if userID, exists := userBackends[backendKey]; exists && userID != "" {
			backendLogger.WithField("user", user).Debug("user already exists in cache")
			continue
		}

		// if user details are not found in cache, create a new user in backend
		// Standardize first/last names for backends (e.g. Fivetran) that do not support ., (, ), or , in names
		newUser, err := backendClient.CreateUser(ctx, &structs.User{
			Email:     userDetails.GetEmail(),
			UserName:  user,
			Role:      fivetran.AccountReviewerRole,
			FirstName: utils.StandardizeNameForBackend(userDetails.GetDisplayName()),
			LastName:  utils.StandardizeNameForBackend(userDetails.GetSN()),
		})
		if err != nil {
			backendLogger.WithField("user", user).WithError(err).Error("error creating user in backend")
			errs = append(errs, err)
			continue
		}
		backendLogger.WithField("user", user).Debug("created user in backend successfully")

		// Update cache with new user ID (lock required: SetBackend is a read-modify-write
		// and concurrent reconciles for different groups may share the same user)
		r.CacheMutex.Lock()
		err = r.Store.User.SetBackend(ctx, userDetails.GetEmail(), backendKey, newUser.ID)
		r.CacheMutex.Unlock()
		if err != nil {
			backendLogger.Error(err, "error updating user details in cache")
			errs = append(errs, err)
			continue
		}
		backendLogger.WithField("user", user).Debug("updated user details in cache successfully")
	}
	return errors.Join(errs...)
}

func (r *GroupReconciler) fetchOrCreateTeam(ctx context.Context,
	groupName string, backendClient clients.Client,
	backendParams *structs.BackendParams,
	backendLogger *logrus.Entry) (string, error) {

	backendName := backendParams.GetName()
	backendType := backendParams.GetType()

	// Get transformed group name for backend API calls (team name in backend system)
	transformedGroupName, err := utils.GetTransformedGroupName(r.AppConfig, backendType, groupName)
	if err != nil {
		backendLogger.WithError(err).Error("error transforming the group Name")
		return "", err
	}

	backendKey := backendName + "_" + backendType

	// Step 1: Check GroupStore first (using original group name)
	teamID, err := r.Store.Group.GetBackendID(ctx, groupName, backendName, backendType)
	if err != nil {
		backendLogger.WithError(err).Error("error fetching team details from GroupStore")
		return "", err
	}

	if teamID != "" {
		backendLogger.WithField("teamID", teamID).Info("team details found in GroupStore")
		return teamID, nil
	}

	// Step 2: Fallback to TeamStore (using transformed name, populated during preload)
	teamBackends, err := r.Store.Team.GetBackends(ctx, transformedGroupName)
	if err != nil {
		backendLogger.WithError(err).Error("error fetching team details from TeamStore")
		return "", err
	}

	if id, exists := teamBackends[backendKey]; exists && id != "" {
		backendLogger.WithField("teamID", id).Info("team details found in TeamStore, migrating to GroupStore")

		// Migrate data from TeamStore to GroupStore
		if err := r.Store.Group.SetBackend(ctx, groupName, backendName, backendType, id); err != nil {
			backendLogger.WithError(err).Error("error migrating team details to GroupStore")
			return "", err
		}

		backendLogger.Info("successfully migrated team details from TeamStore to GroupStore")
		return id, nil
	}

	// Step 3: Team not found in either store, create a new team
	backendLogger.Info("team details not found in cache, creating a new team")

	newTeam, err := backendClient.CreateTeam(ctx, &structs.Team{
		Name:        transformedGroupName, // Use transformed name for backend API
		Description: "team for " + groupName,
		Role:        fivetran.AccountReviewerRole,
	})
	if err != nil {
		backendLogger.WithError(err).Error("error creating team in backend")
		return "", err
	}

	backendLogger.Info("created team in backend successfully")

	// Store in GroupStore only - TeamStore is populated by preloadCache and used as read-only fallback
	if err := r.Store.Group.SetBackend(ctx, groupName, backendName, backendType, newTeam.ID); err != nil {
		backendLogger.WithError(err).Error("error updating team details in GroupStore")
		return "", err
	}

	backendLogger.Info("updated team details in GroupStore successfully")

	return newTeam.ID, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *GroupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Add an index field for referenced groups
	indexField := "spec.members.groups"
	groupType := &usernautdevv1alpha1.Group{}
	indexFunc := func(obj client.Object) []string {
		group := obj.(*usernautdevv1alpha1.Group)
		return group.Spec.Members.Groups
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), groupType, indexField, indexFunc); err != nil {
		return err
	}

	// Create a mapping function to find all Group CRs that reference a changed Group CR
	mapFunc := func(ctx context.Context, obj client.Object) []reconcile.Request {
		group := obj.(*usernautdevv1alpha1.Group)
		var referencingGroups usernautdevv1alpha1.GroupList

		// Find all Group CRs that reference this Group in their spec.members.groups
		if err := r.List(ctx, &referencingGroups, client.MatchingFields{
			indexField: group.Name,
		}); err != nil {
			logger.Logger(ctx).WithError(err).Error("error listing referencing groups")
			return nil
		}

		// Create reconcile requests for each referencing Group
		var requests []reconcile.Request
		for _, referencingGroup := range referencingGroups.Items {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      referencingGroup.Name,
					Namespace: referencingGroup.Namespace,
				},
			})
		}
		return requests
	}

	labelPredicate := controllerutils.ForceReconcilePredicate()

	maxConcurrentReconciles := r.AppConfig.ControllerConfig.MaxConcurrentReconciles
	if maxConcurrentReconciles <= 0 {
		maxConcurrentReconciles = 1 // default value
	}

	logger.Logger(context.Background()).WithFields(logrus.Fields{
		"maxConcurrentReconciles": maxConcurrentReconciles,
	}).Info("Configuring MaxConcurrentReconciles for Group controller")

	return ctrl.NewControllerManagedBy(mgr).
		For(&usernautdevv1alpha1.Group{}).
		WithEventFilter(predicate.Or(predicate.GenerationChangedPredicate{}, labelPredicate)).
		Watches(
			client.Object(&usernautdevv1alpha1.Group{}),
			handler.EnqueueRequestsFromMapFunc(mapFunc),
		).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: maxConcurrentReconciles,
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](2*time.Second, 1000*time.Second),
		}).
		Complete(r)
}

func (r *GroupReconciler) fetchUniqueGroupMembers(ctx context.Context, groupName,
	namespace string, visitedOnPath map[string]struct{}, missingGroups *[]string, log *logrus.Entry) ([]string, error) {

	log.WithField("group", groupName).Info("fetching group members")

	groupCR := &usernautdevv1alpha1.Group{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: groupName}, groupCR); err != nil {
		if !apierrors.IsNotFound(err) {
			log.WithError(err).Error("error fetching the group CR")
		}
		return nil, err
	}

	// Handle cyclic dependencies for the current recursion path. This is checked only after the
	// group CR is resolved so that a cycle is reported once, by the namespace holding the group.
	if _, ok := visitedOnPath[groupName]; ok {
		log.WithField("group", groupName).Warn("cyclic group dependency detected; returning empty member list")
		return []string{}, nil
	}
	visitedOnPath[groupName] = struct{}{}
	defer delete(visitedOnPath, groupName) // Remove from path when returning.

	members := make([]string, 0)
	members = append(members, groupCR.Spec.Members.Users...)

	for _, subGroup := range groupCR.Spec.Members.Groups {
		foundIn := make([]string, 0, 1)
		membersToAdd := make([]string, 0)
		for _, searchNamespace := range r.WatchedNamespaces {
			subMembers, err := r.fetchUniqueGroupMembers(ctx, subGroup, searchNamespace, visitedOnPath, missingGroups, log)
			if err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("error resolving group %s in namespace %s: %w", subGroup, searchNamespace, err)
			}
			foundIn = append(foundIn, searchNamespace)
			membersToAdd = append(membersToAdd, subMembers...)
		}

		// as we don't have admission webhook, adding a check here to prevent multiple groups
		// with the same name in different namespaces
		switch {
		case len(foundIn) == 0:
			log.WithField("group", subGroup).
				Warn("no group found in namespaces, skipping group members")
			*missingGroups = append(*missingGroups, subGroup)
		case len(foundIn) > 1:
			return nil, fmt.Errorf("multiple groups %s found in namespaces %s", subGroup, strings.Join(foundIn, ", "))
		default:
			members = append(members, membersToAdd...)
		}
	}

	return members, nil
}

func (r *GroupReconciler) deduplicateMembers(members []string) []string {
	// Deduplicate groupMembers before setting status
	uniqueMembersMap := make(map[string]struct{})
	uniqueMembers := make([]string, 0, len(members))
	for _, member := range members {
		if _, exists := uniqueMembersMap[member]; !exists {
			uniqueMembersMap[member] = struct{}{}
			uniqueMembers = append(uniqueMembers, member)
		}
	}
	return uniqueMembers
}

func (r *GroupReconciler) setOwnerReference(ctx context.Context, groupCR *usernautdevv1alpha1.Group, log *logrus.Entry) error {
	// Determine the desired owner references from parent groups
	desiredOwnerRefs := make(map[types.UID]metav1.OwnerReference)
	for _, parentGroupName := range groupCR.Spec.Members.Groups {
		parentGroupCR := &usernautdevv1alpha1.Group{}
		if err := r.Get(ctx,
			client.ObjectKey{Namespace: groupCR.Namespace, Name: parentGroupName}, parentGroupCR); err != nil {
			if apierrors.IsNotFound(err) {
				// Kubernetes resolves owner references within the namespace of the dependent, and
				// garbage collects the dependent when the owner is absent there. A group referenced
				// from another watched namespace therefore cannot own this CR. Membership
				// resolution reports the reference if it does not exist in any watched namespace.
				log.WithField("group", parentGroupName).
					Info("referenced group not present in this namespace; skipping owner reference")
				continue
			}
			log.WithError(err).Error("error fetching the parent group CR")
			return err
		}
		blockOwnerDeletion := true
		desiredOwnerRefs[parentGroupCR.UID] = metav1.OwnerReference{
			APIVersion:         usernautdevv1alpha1.GroupVersion.String(),
			Kind:               "Group",
			Name:               parentGroupCR.Name,
			UID:                parentGroupCR.UID,
			BlockOwnerDeletion: &blockOwnerDeletion,
		}
	}

	// Separate existing owner references into Group and non-Group kinds
	var nonGroupOwnerRefs []metav1.OwnerReference
	existingGroupOwnerRefs := make(map[types.UID]struct{})
	for _, ref := range groupCR.OwnerReferences {
		if ref.Kind == "Group" && ref.APIVersion == usernautdevv1alpha1.GroupVersion.String() {
			existingGroupOwnerRefs[ref.UID] = struct{}{}
		} else {
			nonGroupOwnerRefs = append(nonGroupOwnerRefs, ref)
		}
	}

	// Check if an update is needed by comparing desired and existing Group owner references
	needsUpdate := false
	if len(desiredOwnerRefs) != len(existingGroupOwnerRefs) {
		needsUpdate = true
	} else {
		for uid := range desiredOwnerRefs {
			if _, ok := existingGroupOwnerRefs[uid]; !ok {
				needsUpdate = true
				break
			}
		}
	}

	if !needsUpdate {
		return nil
	}

	// Construct the new list of owner references and update the CR
	newOwnerRefs := make([]metav1.OwnerReference, 0, len(desiredOwnerRefs)+len(nonGroupOwnerRefs))
	newOwnerRefs = append(newOwnerRefs, nonGroupOwnerRefs...)
	for _, ref := range desiredOwnerRefs {
		newOwnerRefs = append(newOwnerRefs, ref)
	}

	groupCR.OwnerReferences = newOwnerRefs
	if err := r.Update(ctx, groupCR); err != nil {
		log.WithError(err).Error("error updating the group CR with owner reference")
		return err
	}

	return nil
}

func (r *GroupReconciler) setupLdapSync(backendType string,
	backendName string,
	backendClient clients.Client,
	groupName string,
	backends []usernautdevv1alpha1.Backend,
	backendLogger *logrus.Entry,
) (bool, error) {
	switch backendType {
	case "gitlab":
		dependsOn := r.AppConfig.BackendMap["gitlab"][backendName].DependsOn

		if dependsOn.Type == "" && dependsOn.Name == "" {
			backendLogger.Infof("no ldap dependant found for %s backend", dependsOn.Type)
			return false, nil
		}

		// Check if the dependent backend exists in cache (using original group name)
		err := r.ldapDependantChecks(dependsOn, groupName, backendLogger)
		if err != nil {
			return false, err
		}

		if !isGroupCRHasDependants(backends, dependsOn) {
			return false, fmt.Errorf("ldap dependants for %s backend doesn't exist in group CR", backendType)
		}

		gitlabClient, ok := backendClient.(*gitlab.GitlabClient)
		if !ok {
			return false, errors.New("backend client is not a GitlabClient")
		}
		gitlabClient.SetLdapSync(true, groupName)
		backendLogger.Infof("ldap sync setup successfully for %s", backendType)
		return true, nil
	}
	return false, nil
}

func (r *GroupReconciler) ldapDependantChecks(dependsOn config.Dependant, groupName string, backendLogger *logrus.Entry) error {
	dependantType, ok := r.AppConfig.BackendMap[dependsOn.Type]
	if !ok {
		return fmt.Errorf("ldap dependant type %s not found in BackendMap", dependsOn.Type)
	}
	dependantName, ok := dependantType[dependsOn.Name]
	if !ok {
		return fmt.Errorf("ldap dependant name %s not found in BackendMap[%s]", dependsOn.Name, dependsOn.Type)
	}
	if !dependantName.Enabled {
		return fmt.Errorf("%s is not enabled", dependsOn.Type)
	}

	// Check if the group exists in cache with the dependent backend configured

	// First check GroupStore (using original group name)
	exists, err := r.Store.Group.BackendExists(context.Background(), groupName, dependsOn.Name, dependsOn.Type)
	if err == nil && exists {
		return nil
	}

	// Fallback to TeamStore (using transformed name)
	transformedGroupName, err := utils.GetTransformedGroupName(r.AppConfig, dependsOn.Type, groupName)
	if err != nil {
		backendLogger.WithError(err).Error("error transforming group name for ldap dependant check")
		return err
	}

	backendKey := dependsOn.Name + "_" + dependsOn.Type
	teamBackends, err := r.Store.Team.GetBackends(context.Background(), transformedGroupName)
	if err != nil {
		backendLogger.WithError(err).Error("error fetching team from TeamStore for ldap dependant check")
		return err
	}

	if _, found := teamBackends[backendKey]; found {
		return nil
	}

	backendLogger.Error("dependent backend not found in cache for group, skipping ldap sync")
	return fmt.Errorf("dependent backend %s not found in cache for group %s", backendKey, groupName)
}

func isGroupCRHasDependants(backends []usernautdevv1alpha1.Backend, dependsOn config.Dependant) bool {
	for _, backend := range backends {
		if backend.Type == dependsOn.Type && backend.Name == dependsOn.Name {
			return true
		}
	}
	return false
}
