package groupmembers

import (
	"context"
	"fmt"
	"time"

	v1alpha1 "github.com/redhat-data-and-ai/usernaut/api/v1alpha1"
	"github.com/redhat-data-and-ai/usernaut/pkg/clients/ldap/types"
	"github.com/redhat-data-and-ai/usernaut/pkg/logger"
)

const ldapSearchRetries = 3

// Client is the LDAP surface needed to resolve query-based group membership.
type Client interface {
	BuildLDAPQueryString(ctx context.Context, query *v1alpha1.LDAPQuery) (string, error)
	BuildLDAPQueryStringForIncludeManager(ctx context.Context, query *v1alpha1.LDAPQuery) (string, error)
	GetQueryMembers(ctx context.Context, query string) (types.QueryMembers, error)
	GetBulkUserLDAPData(ctx context.Context, userIDs []string) (map[string]map[string]interface{}, error)
}

// Service resolves a Group CR membership query into member UIDs.
// It orchestrates search, optional report expansion, include_manager enrichment,
// and result_options transforms.
type Service struct {
	client Client
}

// New returns a Service that uses the given client.
func New(client Client) *Service {
	return &Service{client: client}
}

// Members returns the final member UID list for a membership query.
func (s *Service) Members(
	ctx context.Context,
	query *v1alpha1.LDAPQuery,
) (types.QueryMembers, error) {
	members, err := s.fetchQueryMembers(ctx, query)
	if err != nil {
		return types.QueryMembers{}, err
	}

	var managers types.QueryMembers
	hasIndirectReports := queryHasIndirectReports(query)

	if hasIndirectReports {
		members, managers, err = s.fetchIndirectReports(ctx, query, members)
		if err != nil {
			return nil, err
		}
	}

	if !hasIndirectReports && queryResultOptions(query).IncludeOnlyManagers {
		managers = s.filterManagersFromMembers(ctx, members).Dedupe()
	}

	members, managers, err = s.addManagersFromQuery(ctx, query, members, managers)
	if err != nil {
		return nil, err
	}

	return applyResultOptions(members, managers, query).Dedupe(), nil
}

// fetchQueryMembers runs a single LDAP search for the query (no report expansion).
func (s *Service) fetchQueryMembers(ctx context.Context, query *v1alpha1.LDAPQuery) (types.QueryMembers, error) {
	log := logger.Logger(ctx).WithField("fetching query members", query)

	log.WithField("ldap_query", query).Info("building query string from YAML")
	queryString, err := s.client.BuildLDAPQueryString(ctx, query)
	if err != nil {
		log.WithError(err).Error("failed to build ldap query from spec")
		return nil, err
	}
	log.WithField("query_string", queryString).Info("query string built successfully")

	members, err := s.getQueryMembersWithRetry(ctx, queryString)
	if err != nil {
		log.WithError(err).Error("failed to fetch users from LDAP using the query after retries")
		return nil, err
	}

	if len(members) == 0 {
		log.Info("no users found in LDAP using the query")
		return nil, nil
	}
	log.WithField("query_members_count", len(members)).Info("query members fetched successfully")
	return members.Dedupe(), nil
}

// fetchUsersByUID loads UID + manager for the given UIDs via bulk LDAP.
// UIDs absent from the bulk response are omitted.
func (s *Service) fetchUsersByUID(ctx context.Context, uids []string) (types.QueryMembers, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	log := logger.Logger(ctx)

	bulkData, err := s.client.GetBulkUserLDAPData(ctx, uids)
	if err != nil {
		log.WithError(err).Error("failed to bulk-fetch manager details")
		return nil, err
	}

	out := make(types.QueryMembers, 0, len(bulkData))
	for _, uid := range uids {
		userData, ok := bulkData[uid]
		if !ok {
			continue
		}
		mgr, _ := userData["manager"].(string)
		out = append(out, types.QueryMember{UID: uid, Manager: mgr})
	}
	return out, nil
}

// fetchIndirectReports expands include_indirect_reports: for each IR manager root,
// walk the reporting tree with manager-only probes to find intermediate managers
// (even if they fail other query constraints), then re-run the full query with that
// root manager value rewritten to each intermediate. Managers returned are those
// intermediates that yielded at least one matching report.
func (s *Service) fetchIndirectReports(
	ctx context.Context,
	query *v1alpha1.LDAPQuery,
	baseMembers types.QueryMembers,
) (
	members types.QueryMembers,
	managers types.QueryMembers,
	err error,
) {
	log := logger.Logger(ctx)
	members = append(types.QueryMembers(nil), baseMembers...)
	log.Info("has manager filter with include_indirect_reports, fetching indirect reports")

	for _, managerUID := range extractManagerUIDsFromQueryForIndirectReports(query) {
		indirectManagers, err := s.fetchIndirectReportsManagers(ctx, managerUID)
		if err != nil {
			return nil, nil, err
		}

		for _, indirectManager := range indirectManagers {
			query := &v1alpha1.LDAPQuery{
				Operator: query.Operator,
				Filters:  replaceManagerInFiltersFrom(query.Filters, managerUID, indirectManager.UID, query.Options),
			}

			foundMembers, fetchErr := s.fetchQueryMembers(ctx, query)
			if fetchErr != nil {
				log.WithError(fetchErr).WithField("manager", indirectManager.UID).Error("error fetching indirect reports")
				continue
			}

			if len(foundMembers) == 0 {
				continue
			}

			log.WithField("manager", indirectManager.UID).WithField("reports_count", len(foundMembers)).Info("reports found")
			members = append(members, foundMembers...)
			managers = append(managers, indirectManager)
		}
	}

	return members.Dedupe(), managers.Dedupe(), nil
}

// fetchIndirectReportsManagers walks the reporting tree under rootManagerUID using
// manager-only filters and returns people who themselves have reports.
func (s *Service) fetchIndirectReportsManagers(
	ctx context.Context,
	rootManagerUID string,
) (types.QueryMembers, error) {
	log := logger.Logger(ctx).WithField("manager", rootManagerUID)

	directReports, err := s.fetchQueryMembers(ctx, managerOnlyQuery(rootManagerUID))
	if err != nil {
		return nil, err
	}

	if len(directReports) == 0 {
		return nil, nil
	}

	seen := map[string]struct{}{rootManagerUID: {}}
	var indirectManagers types.QueryMembers
	queue := append(types.QueryMembers(nil), directReports...)

	for len(queue) > 0 {
		member := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if _, exists := seen[member.UID]; exists {
			continue
		}
		seen[member.UID] = struct{}{}

		nestedReports, err := s.fetchQueryMembers(ctx, managerOnlyQuery(member.UID))
		if err != nil {
			log.WithError(err).WithField("member", member.UID).Error("error fetching nested manager reports")
			return nil, err
		}
		if len(nestedReports) == 0 {
			continue
		}
		indirectManagers = append(indirectManagers, member)
		queue = append(queue, nestedReports...)
	}

	return indirectManagers.Dedupe(), nil
}

// extractManagers returns members who have at least one direct report (manager-only probe).
func (s *Service) filterManagersFromMembers(
	ctx context.Context,
	candidates types.QueryMembers,
) types.QueryMembers {
	log := logger.Logger(ctx)
	var managers types.QueryMembers
	seen := make(map[string]struct{}, len(candidates))
	for _, member := range candidates {
		if _, ok := seen[member.UID]; ok {
			continue
		}
		seen[member.UID] = struct{}{}
		reports, err := s.fetchQueryMembers(ctx, managerOnlyQuery(member.UID))
		if err != nil {
			log.WithError(err).WithField("manager", member.UID).Error("error fetching reports")
			continue
		}
		if len(reports) > 0 {
			managers = append(managers, member)
		}
	}
	return managers
}

func managerOnlyQuery(managerUID string) *v1alpha1.LDAPQuery {
	return &v1alpha1.LDAPQuery{
		Operator: "and",
		Filters: []v1alpha1.LDAPFilter{
			{Key: "manager", Criteria: "equals", Value: managerUID},
		},
	}
}

// getQueryMembersWithRetry runs GetQueryMembers with a short retry loop for transient failures.
func (s *Service) getQueryMembersWithRetry(ctx context.Context, queryString string) (types.QueryMembers, error) {
	log := logger.Logger(ctx).WithField("query_string", queryString)
	var (
		members types.QueryMembers
		err     error
	)
	for attempt := 1; attempt <= ldapSearchRetries; attempt++ {
		members, err = s.client.GetQueryMembers(ctx, queryString)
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
