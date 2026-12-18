package groupmembers

import (
	"context"

	v1alpha1 "github.com/redhat-data-and-ai/usernaut/api/v1alpha1"
	"github.com/redhat-data-and-ai/usernaut/pkg/clients/ldap/types"
	"github.com/redhat-data-and-ai/usernaut/pkg/logger"
)

// addManagersFromQuery resolves include_manager via an LDAP search (manager
// filters rewritten to uid=...), matching the previous controller path, and
// merges those users into the member and manager sets.
func (s *Service) addManagersFromQuery(
	ctx context.Context,
	query *v1alpha1.LDAPQuery,
	members, managers types.QueryMembers,
) (types.QueryMembers, types.QueryMembers, error) {
	if len(extractManagersInfoFromQuery(query)) == 0 {
		return members, managers, nil
	}

	log := logger.Logger(ctx)
	queryString, err := s.client.BuildLDAPQueryStringForIncludeManager(ctx, query)
	if err != nil {
		log.WithError(err).Error("failed to build ldap query from spec for include manager")
		return nil, nil, err
	}

	log.WithField("query_string", queryString).Info("query string built successfully for include manager")
	found, err := s.getQueryMembersWithRetry(ctx, queryString)
	if err != nil {
		log.WithError(err).Error("failed to fetch users from LDAP using the query after retries")
		return nil, nil, err
	}

	found = found.Dedupe()
	return append(members, found...), append(managers, found...), nil
}

// applyResultOptions applies include_only_managers and of-result result_options.
func applyResultOptions(members, managers types.QueryMembers, query *v1alpha1.LDAPQuery) types.QueryMembers {
	opts := queryResultOptions(query)

	if opts.IncludeOnlyManagers {
		members = managers
	}

	if opts.IncludeManagersOfResult {
		members = append(members, members.Managers()...)
	}

	if opts.IncludeOnlyManagersOfResult {
		return members.Managers()
	}

	return members
}
