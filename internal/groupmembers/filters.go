package groupmembers

import (
	"strings"

	v1alpha1 "github.com/redhat-data-and-ai/usernaut/api/v1alpha1"
	"github.com/redhat-data-and-ai/usernaut/pkg/clients/ldap/types"
)

// replaceManagerInFiltersFrom rewrites IR-enabled manager filters to toUID.
// When fromUID is empty, every IR-enabled manager filter is rewritten.
// When fromUID is set, only IR-enabled manager filters whose value equals fromUID
// are rewritten (main-style per-root-manager expansion).
// Other filters are left unchanged. Duplicate rewritten manager filters with the
// same criteria and value are collapsed.
func replaceManagerInFiltersFrom(
	filters []v1alpha1.LDAPFilter,
	fromUID, toUID string,
	fallbackFilterOptions *v1alpha1.LDAPQueryOptions,
) []v1alpha1.LDAPFilter {
	if len(filters) == 0 {
		return []v1alpha1.LDAPFilter{}
	}
	result := make([]v1alpha1.LDAPFilter, 0, len(filters))
	seenManagers := make(map[string]struct{})
	for _, filter := range filters {
		if filter.LDAPQuery != nil {
			// Root options fallbacks do not apply inside nested ldap_query.
			result = append(result, v1alpha1.LDAPFilter{
				LDAPQuery: &v1alpha1.LDAPNestedQuery{
					Operator: filter.LDAPQuery.Operator,
					Filters:  replaceManagerInFiltersFrom(filter.LDAPQuery.Filters, fromUID, toUID, nil),
				},
			})
			continue
		}

		copied := copyLDAPFilter(filter)
		if !filterHasIndirectReports(filter, fallbackFilterOptions) {
			result = append(result, copied)
			continue
		}
		if fromUID != "" && strings.TrimSpace(filter.Value) != fromUID {
			result = append(result, copied)
			continue
		}

		copied.Value = toUID

		if _, ok := seenManagers[toUID]; ok {
			continue
		}
		seenManagers[toUID] = struct{}{}
		result = append(result, copied)
	}
	return result
}

func copyLDAPFilter(filter v1alpha1.LDAPFilter) v1alpha1.LDAPFilter {
	copied := v1alpha1.LDAPFilter{
		Key:      filter.Key,
		Criteria: filter.Criteria,
		Value:    filter.Value,
	}
	if filter.Options != nil {
		opts := *filter.Options
		copied.Options = &opts
	}
	return copied
}

func isManagerFilter(filter v1alpha1.LDAPFilter) bool {
	return strings.EqualFold(strings.TrimSpace(filter.Key), "manager")
}

func filterHasIndirectReports(filter v1alpha1.LDAPFilter, fallbackFilterOptions *v1alpha1.LDAPQueryOptions) bool {
	if !isManagerFilter(filter) {
		return false
	}

	if filter.Criteria != "equals" {
		return false
	}

	if filter.Options != nil {
		return filter.Options.IncludeIndirectReports
	}

	return fallbackFilterOptions != nil && fallbackFilterOptions.IncludeIndirectReports
}

func filterHasIncludeManagers(filter v1alpha1.LDAPFilter, fallbackFilterOptions *v1alpha1.LDAPQueryOptions) bool {
	if !isManagerFilter(filter) {
		return false
	}
	if filter.Options != nil {
		return filter.Options.IncludeManager
	}
	return fallbackFilterOptions != nil && fallbackFilterOptions.IncludeManager
}

func queryResultOptions(query *v1alpha1.LDAPQuery) v1alpha1.LDAPQueryResultOptions {
	if query == nil || query.ResultOptions == nil {
		return v1alpha1.LDAPQueryResultOptions{}
	}
	return *query.ResultOptions
}

func filtersHasIndirectReports(filters []v1alpha1.LDAPFilter, fallbackFilterOptions *v1alpha1.LDAPQueryOptions) bool {
	for _, filter := range filters {
		if filterHasIndirectReports(filter, fallbackFilterOptions) {
			return true
		}
		if filter.LDAPQuery != nil && filtersHasIndirectReports(filter.LDAPQuery.Filters, nil) {
			return true
		}
	}
	return false
}

// extractManagersInfoFromQuery returns unique manager filter UIDs.
// forIncludeManagers selects include_manager filters. forIndirectReports selects
// manager-equals filters with include_indirect_reports. Nested filters do not
// inherit root options. When both flags are set, a filter must match both.
func extractManagersInfoFromQuery(
	query *v1alpha1.LDAPQuery,
	requiredFilterOptions func(filter v1alpha1.LDAPFilter, fallbackFilterOptions *v1alpha1.LDAPQueryOptions) bool,
) types.QueryMembers {
	if query == nil {
		return nil
	}

	seen := make(map[string]struct{})
	var out types.QueryMembers

	var extractFn func(filters []v1alpha1.LDAPFilter, fallbackFilterOptions *v1alpha1.LDAPQueryOptions)
	extractFn = func(filters []v1alpha1.LDAPFilter, fallbackFilterOptions *v1alpha1.LDAPQueryOptions) {
		for _, filter := range filters {
			if filter.LDAPQuery != nil {
				extractFn(filter.LDAPQuery.Filters, nil)
				continue
			}

			if !requiredFilterOptions(filter, fallbackFilterOptions) {
				continue
			}

			uid := strings.TrimSpace(filter.Value)
			if uid == "" {
				continue
			}
			if _, ok := seen[uid]; ok {
				continue
			}
			seen[uid] = struct{}{}
			out = append(out, types.QueryMember{UID: uid})
		}
	}

	extractFn(query.Filters, query.Options)
	return out
}
