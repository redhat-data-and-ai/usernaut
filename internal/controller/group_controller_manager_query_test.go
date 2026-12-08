package controller

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	usernautdevv1alpha1 "github.com/redhat-data-and-ai/usernaut/api/v1alpha1"
	"github.com/redhat-data-and-ai/usernaut/pkg/clients/ldap"
)

func TestQueryHasManagerFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		query *usernautdevv1alpha1.LDAPQuery
		want  bool
	}{
		{
			name:  "nil query",
			query: nil,
			want:  false,
		},
		{
			name: "top level manager",
			query: &usernautdevv1alpha1.LDAPQuery{
				Operator: "and",
				Filters: []usernautdevv1alpha1.LDAPFilter{
					{Key: "manager", Criteria: "equals", Value: "mgrAlpha"},
				},
			},
			want: true,
		},
		{
			name: "nested manager only",
			query: &usernautdevv1alpha1.LDAPQuery{
				Operator: "and",
				Filters: []usernautdevv1alpha1.LDAPFilter{
					{
						LDAPQuery: &usernautdevv1alpha1.LDAPQuery{
							Operator: "or",
							Filters: []usernautdevv1alpha1.LDAPFilter{
								{Key: "title", Criteria: "contains", Value: "engineer"},
								{
									LDAPQuery: &usernautdevv1alpha1.LDAPQuery{
										Operator: "and",
										Filters: []usernautdevv1alpha1.LDAPFilter{
											{
												LDAPQuery: &usernautdevv1alpha1.LDAPQuery{
													Operator: "or",
													Filters: []usernautdevv1alpha1.LDAPFilter{
														{Key: "manager", Criteria: "equals", Value: "mgrBeta"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			want: true,
		},
		{
			name: "no manager anywhere",
			query: &usernautdevv1alpha1.LDAPQuery{
				Operator: "and",
				Filters: []usernautdevv1alpha1.LDAPFilter{
					{Key: "title", Criteria: "contains", Value: "engineer"},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, queryHasManagerFilter(tt.query))
		})
	}
}

func TestExtractManagerUIDsFromQuery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		query *usernautdevv1alpha1.LDAPQuery
		want  []string
	}{
		{
			name:  "nil query",
			query: nil,
			want:  []string{},
		},
		{
			name: "top level only",
			query: &usernautdevv1alpha1.LDAPQuery{
				Operator: "or",
				Filters: []usernautdevv1alpha1.LDAPFilter{
					{Key: "manager", Criteria: "equals", Value: "mgrAlpha"},
					{Key: "manager", Criteria: "equals", Value: "mgrBeta"},
				},
			},
			want: []string{"mgrAlpha", "mgrBeta"},
		},
		{
			name: "nested and deduplicated",
			query: &usernautdevv1alpha1.LDAPQuery{
				Operator: "and",
				Filters: []usernautdevv1alpha1.LDAPFilter{
					{
						LDAPQuery: &usernautdevv1alpha1.LDAPQuery{
							Operator: "or",
							Filters: []usernautdevv1alpha1.LDAPFilter{
								{Key: "manager", Criteria: "equals", Value: "mgrAlpha"},
								{
									LDAPQuery: &usernautdevv1alpha1.LDAPQuery{
										Operator: "and",
										Filters: []usernautdevv1alpha1.LDAPFilter{
											{Key: "manager", Criteria: "equals", Value: "mgrAlpha"},
											{Key: "manager", Criteria: "equals", Value: "mgrBeta"},
										},
									},
								},
							},
						},
					},
				},
			},
			want: []string{"mgrAlpha", "mgrBeta"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, extractManagerUIDsFromQuery(tt.query))
		})
	}
}

// fakeDirectory is an in-memory LDAP that evaluates LDAPQuery specs.
type fakeDirectory struct {
	ldap.LDAPClient
	people        map[string]map[string]string // uid -> attribute -> value
	queries       []*usernautdevv1alpha1.LDAPQuery
	failReportsOf string // fail the walk search for this manager UID
}

func (f *fakeDirectory) BuildLDAPQueryFromSpec(_ context.Context, query *usernautdevv1alpha1.LDAPQuery) (string, error) {
	if hasMixedFilterItem(query) {
		return "", errors.New("filter item cannot have both key/criteria/value and ldap_query")
	}
	f.queries = append(f.queries, query)
	return strconv.Itoa(len(f.queries) - 1), nil
}

func (f *fakeDirectory) GetQueryMembers(_ context.Context, id string) ([]string, error) {
	idx, _ := strconv.Atoi(id)
	query := f.queries[idx]
	if f.failReportsOf != "" && len(query.Filters) == 1 && query.Filters[0].Value == f.failReportsOf {
		return nil, errors.New("ldap unavailable")
	}
	result := []string{}
	for uid, attrs := range f.people {
		if matchQuery(query, attrs) {
			result = append(result, uid)
		}
	}
	sort.Strings(result)
	return result, nil
}

// hasMixedFilterItem mirrors the builder's check for items with both key/value and ldap_query.
func hasMixedFilterItem(query *usernautdevv1alpha1.LDAPQuery) bool {
	for _, filter := range query.Filters {
		if filter.LDAPQuery != nil && (filter.Key != "" || filter.Criteria != "" || filter.Value != "" || hasMixedFilterItem(filter.LDAPQuery)) {
			return true
		}
	}
	return false
}

func matchQuery(query *usernautdevv1alpha1.LDAPQuery, attrs map[string]string) bool {
	isAnd := strings.EqualFold(query.Operator, "and")
	for _, filter := range query.Filters {
		var ok bool
		if filter.LDAPQuery != nil {
			ok = matchQuery(filter.LDAPQuery, attrs)
		} else {
			actual, want := strings.ToLower(attrs[filter.Key]), strings.ToLower(filter.Value)
			switch filter.Criteria {
			case "equals":
				ok = actual == want
			case "not":
				ok = actual != want
			case "contains":
				ok = strings.Contains(actual, want)
			}
		}
		if ok != isAnd {
			return ok
		}
	}
	return isAnd
}

func person(manager, co string) map[string]string {
	return map[string]string{"manager": manager, "co": co}
}

func mgr(criteria, uid string) usernautdevv1alpha1.LDAPFilter {
	return usernautdevv1alpha1.LDAPFilter{Key: "manager", Criteria: criteria, Value: uid}
}

func coIs(value string) usernautdevv1alpha1.LDAPFilter {
	return usernautdevv1alpha1.LDAPFilter{Key: "co", Criteria: "equals", Value: value}
}

func group(op string, filters ...usernautdevv1alpha1.LDAPFilter) usernautdevv1alpha1.LDAPFilter {
	return usernautdevv1alpha1.LDAPFilter{LDAPQuery: query(op, filters...)}
}

func query(op string, filters ...usernautdevv1alpha1.LDAPFilter) *usernautdevv1alpha1.LDAPQuery {
	return &usernautdevv1alpha1.LDAPQuery{Operator: op, Filters: filters}
}

// sampleOrg:
//
//	a                          b
//	└── a1 (usa)               └── b1 (ind)
//	    ├── x (ind)                ├── p (usa)
//	    └── y (usa)                └── q (ind)
func sampleOrg() map[string]map[string]string {
	return map[string]map[string]string{
		"a":  person("ceo", "usa"),
		"b":  person("ceo", "usa"),
		"a1": person("a", "usa"),
		"x":  person("a1", "ind"),
		"y":  person("a1", "usa"),
		"b1": person("b", "ind"),
		"p":  person("b1", "usa"),
		"q":  person("b1", "ind"),
	}
}

func fetchMembers(t *testing.T, org map[string]map[string]string, q *usernautdevv1alpha1.LDAPQuery, indirect bool) []string {
	t.Helper()
	r := &GroupReconciler{LdapConn: &fakeDirectory{people: org}}
	got, err := r.fetchQueryMembers(context.Background(), q, indirect)
	require.NoError(t, err)
	return got
}

// The walk must pass through a1 (usa) to reach x (ind).
func TestFetchQueryMembers_WalkIgnoresNonManagerFilters(t *testing.T) {
	t.Parallel()
	q := query("and", coIs("ind"), group("or", mgr("equals", "a"), mgr("equals", "b")))

	assert.ElementsMatch(t, []string{"b1"}, fetchMembers(t, sampleOrg(), q, false))
	assert.ElementsMatch(t, []string{"x", "b1", "q"}, fetchMembers(t, sampleOrg(), q, true))
}

// Each manager keeps its own condition: India under a, USA under b.
func TestFetchQueryMembers_ConditionsStayOnTheirOwnManager(t *testing.T) {
	t.Parallel()
	q := query("or",
		group("and", mgr("equals", "a"), coIs("ind")),
		group("and", mgr("equals", "b"), coIs("usa")),
	)
	assert.ElementsMatch(t, []string{"x", "p"}, fetchMembers(t, sampleOrg(), q, true))
}

// not excludes a's whole tree, not only a's direct reports.
func TestFetchQueryMembers_NotExcludesWholeTree(t *testing.T) {
	t.Parallel()
	q := query("and", coIs("ind"), mgr("not", "a"))
	assert.ElementsMatch(t, []string{"b1", "q"}, fetchMembers(t, sampleOrg(), q, true))
}

func TestFetchQueryMembers_WalkErrorFailsInsteadOfDroppingMembers(t *testing.T) {
	t.Parallel()
	r := &GroupReconciler{LdapConn: &fakeDirectory{people: sampleOrg(), failReportsOf: "a1"}}
	_, err := r.fetchQueryMembers(context.Background(), query("and", mgr("equals", "a")), true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a1")
}

func TestFetchQueryMembers_ReportingCycleTerminates(t *testing.T) {
	t.Parallel()
	org := map[string]map[string]string{
		"root":  person("loopB", "usa"),
		"loopA": person("root", "usa"),
		"loopB": person("loopA", "ind"),
	}
	q := query("and", coIs("ind"), mgr("equals", "root"))
	assert.ElementsMatch(t, []string{"loopB"}, fetchMembers(t, org, q, true))
}

// rajesh contains "raj" but is not under a *ctri* manager.
//
//	ctrielof          actrin            someoneElse
//	└── raj           └── anu           └── rajesh
//	    └── dev1          └── dev2          └── dev9
func TestFetchQueryMembers_ContainsWalksExactlyBelowMatchingManagers(t *testing.T) {
	t.Parallel()
	org := map[string]map[string]string{
		"ctrielof":    person("ceo", "usa"),
		"actrin":      person("ceo", "usa"),
		"someoneElse": person("ceo", "usa"),
		"raj":         person("ctrielof", "ind"),
		"dev1":        person("raj", "ind"),
		"anu":         person("actrin", "ind"),
		"dev2":        person("anu", "ind"),
		"rajesh":      person("someoneElse", "ind"),
		"dev9":        person("rajesh", "ind"),
	}
	q := query("and", mgr("contains", "ctri"))

	assert.ElementsMatch(t, []string{"raj", "anu"}, fetchMembers(t, org, q, false))
	assert.ElementsMatch(t, []string{"raj", "dev1", "anu", "dev2"}, fetchMembers(t, org, q, true))
}

// Invalid items must stay rejected after widening.
func TestFetchQueryMembers_InvalidMixedFilterRejected(t *testing.T) {
	t.Parallel()
	mixed := group("or", mgr("equals", "a"))
	mixed.Key, mixed.Criteria, mixed.Value = "co", "equals", "ind"

	r := &GroupReconciler{LdapConn: &fakeDirectory{people: sampleOrg()}}
	_, err := r.fetchQueryMembers(context.Background(), query("and", mixed), true)
	require.Error(t, err)
}

// An exact value that looks like "contains:..." is still walked exactly.
func TestFetchQueryMembers_ExactValueNotTreatedAsContains(t *testing.T) {
	t.Parallel()
	org := map[string]map[string]string{
		"contains:a": person("ceo", "usa"),
		"z":          person("contains:a", "usa"),
		"z1":         person("z", "ind"),
		"a":          person("ceo", "usa"),
		"w":          person("a", "usa"),
		"w1":         person("w", "ind"),
	}
	q := query("and", mgr("equals", "contains:a"))
	assert.ElementsMatch(t, []string{"z", "z1"}, fetchMembers(t, org, q, true))
}
