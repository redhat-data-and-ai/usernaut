package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	usernautdevv1alpha1 "github.com/redhat-data-and-ai/usernaut/api/v1alpha1"
	"github.com/redhat-data-and-ai/usernaut/internal/controller/mocks"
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

var errLDAPUnavailable = errors.New("ldap unavailable")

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

// expectWalk expects one walk search for person's direct reports.
func expectWalk(m *mocks.MockLDAPClient, person string, reports ...string) {
	m.EXPECT().BuildLDAPQueryFromSpec(gomock.Any(), query("and", mgr("equals", person))).Return(person, nil)
	m.EXPECT().GetQueryMembers(gomock.Any(), person).Return(reports, nil)
}

func TestExpandManagerQuery(t *testing.T) {
	t.Parallel()
	exact := func(v string) managerWalkKey { return managerWalkKey{value: v} }
	mixed := group("or", mgr("equals", "a"))
	mixed.Key, mixed.Value = "co", "ind"
	mixedWant := group("or", mgr("equals", "a"), mgr("equals", "a1"))
	mixedWant.Key, mixedWant.Value = "co", "ind"

	tests := []struct {
		name string
		in   *usernautdevv1alpha1.LDAPQuery
		subs map[managerWalkKey][]string
		want *usernautdevv1alpha1.LDAPQuery
	}{
		{
			name: "equals under and is wrapped in or",
			in:   query("and", coIs("ind"), mgr("equals", "a")),
			subs: map[managerWalkKey][]string{exact("a"): {"a1"}},
			want: query("and", coIs("ind"), group("or", mgr("equals", "a"), mgr("equals", "a1"))),
		},
		{
			name: "equals under or is spliced",
			in:   query("or", mgr("equals", "a"), mgr("equals", "b")),
			subs: map[managerWalkKey][]string{exact("a"): {"a1"}},
			want: query("or", mgr("equals", "a"), mgr("equals", "a1"), mgr("equals", "b")),
		},
		{
			name: "not under and excludes the whole tree",
			in:   query("and", coIs("ind"), mgr("not", "a")),
			subs: map[managerWalkKey][]string{exact("a"): {"a1"}},
			want: query("and", coIs("ind"), mgr("not", "a"), mgr("not", "a1")),
		},
		{
			name: "not under or is wrapped in and",
			in:   query("or", coIs("ind"), mgr("not", "a")),
			subs: map[managerWalkKey][]string{exact("a"): {"a1"}},
			want: query("or", coIs("ind"), group("and", mgr("not", "a"), mgr("not", "a1"))),
		},
		{
			name: "each manager keeps its own condition",
			in: query("or",
				group("and", mgr("equals", "a"), coIs("ind")),
				group("and", mgr("equals", "b"), coIs("usa"))),
			subs: map[managerWalkKey][]string{exact("a"): {"a1"}, exact("b"): {"b1"}},
			want: query("or",
				group("and", group("or", mgr("equals", "a"), mgr("equals", "a1")), coIs("ind")),
				group("and", group("or", mgr("equals", "b"), mgr("equals", "b1")), coIs("usa"))),
		},
		{
			name: "contains only at the top, sub-managers exact",
			in:   query("or", mgr("contains", "ctri"), mgr("equals", "ctri")),
			subs: map[managerWalkKey][]string{{contains: true, value: "ctri"}: {"raj"}, exact("ctri"): {"dev"}},
			want: query("or", mgr("contains", "ctri"), mgr("equals", "raj"), mgr("equals", "ctri"), mgr("equals", "dev")),
		},
		{
			name: "no sub-managers leaves the query unchanged",
			in:   query("and", coIs("ind"), mgr("equals", "a")),
			subs: map[managerWalkKey][]string{},
			want: query("and", coIs("ind"), mgr("equals", "a")),
		},
		{
			name: "nested item keeps its own key and value",
			in:   query("and", mixed),
			subs: map[managerWalkKey][]string{exact("a"): {"a1"}},
			want: query("and", mixedWant),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, expandManagerQuery(tt.in, tt.subs))
		})
	}
}

// a -> a1 -> {x, y}: only a1 has reports; each person is searched once.
func TestFindSubManagers_WalksAllLevels(t *testing.T) {
	t.Parallel()
	m := mocks.NewMockLDAPClient(gomock.NewController(t))
	expectWalk(m, "a", "a1")
	expectWalk(m, "a1", "x", "y")
	expectWalk(m, "x")
	expectWalk(m, "y")

	r := &GroupReconciler{LdapConn: m}
	subs, err := r.findSubManagers(context.Background(), []string{"a"}, false, map[string][]string{})
	require.NoError(t, err)
	assert.Equal(t, []string{"a1"}, subs)
}

func TestFindSubManagers_ReportingCycleTerminates(t *testing.T) {
	t.Parallel()
	m := mocks.NewMockLDAPClient(gomock.NewController(t))
	expectWalk(m, "root", "loopA")
	expectWalk(m, "loopA", "loopB")
	expectWalk(m, "loopB", "root")

	r := &GroupReconciler{LdapConn: m}
	subs, err := r.findSubManagers(context.Background(), []string{"root"}, false, map[string][]string{})
	require.NoError(t, err)
	assert.Equal(t, []string{"loopA", "loopB"}, subs)
}

func TestFindSubManagers_WalkErrorFails(t *testing.T) {
	t.Parallel()
	m := mocks.NewMockLDAPClient(gomock.NewController(t))
	expectWalk(m, "a", "a1")
	m.EXPECT().BuildLDAPQueryFromSpec(gomock.Any(), query("and", mgr("equals", "a1"))).Return("a1", nil)
	m.EXPECT().GetQueryMembers(gomock.Any(), "a1").Return(nil, errLDAPUnavailable).Times(3)

	r := &GroupReconciler{LdapConn: m}
	_, err := r.findSubManagers(context.Background(), []string{"a"}, false, map[string][]string{})
	require.ErrorIs(t, err, errLDAPUnavailable)
	assert.Contains(t, err.Error(), `walking reports of "a1"`)
}

// Starts are the reports of *ctri* managers; below them the walk is exact.
func TestFindSubManagersForContains(t *testing.T) {
	t.Parallel()
	m := mocks.NewMockLDAPClient(gomock.NewController(t))
	m.EXPECT().BuildLDAPQueryFromSpec(gomock.Any(), query("and", mgr("contains", "ctri"))).Return("contains", nil)
	m.EXPECT().GetQueryMembers(gomock.Any(), "contains").Return([]string{"raj", "anu"}, nil)
	expectWalk(m, "raj", "dev1")
	expectWalk(m, "anu")
	expectWalk(m, "dev1")

	r := &GroupReconciler{LdapConn: m}
	subs, err := r.findSubManagersForContains(context.Background(), "ctri", map[string][]string{})
	require.NoError(t, err)
	assert.Equal(t, []string{"raj"}, subs)
}

// Walks by manager only, then runs the widened query once.
func TestFetchQueryMembers_RunsExpandedQueryOnce(t *testing.T) {
	t.Parallel()
	m := mocks.NewMockLDAPClient(gomock.NewController(t))
	in := query("and", coIs("ind"), group("or", mgr("equals", "a"), mgr("equals", "b")))
	m.EXPECT().BuildLDAPQueryFromSpec(gomock.Any(), in).Return("validate", nil)
	expectWalk(m, "a", "a1")
	expectWalk(m, "a1", "x")
	expectWalk(m, "x")
	expectWalk(m, "b")
	final := query("and", coIs("ind"), group("or", mgr("equals", "a"), mgr("equals", "a1"), mgr("equals", "b")))
	m.EXPECT().BuildLDAPQueryFromSpec(gomock.Any(), final).Return("final", nil)
	m.EXPECT().GetQueryMembers(gomock.Any(), "final").Return([]string{"x", "x"}, nil)

	r := &GroupReconciler{LdapConn: m}
	got, err := r.fetchQueryMembers(context.Background(), in, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"x"}, got)
}

func TestFetchQueryMembers_InvalidQueryFailsBeforeWalk(t *testing.T) {
	t.Parallel()
	errInvalid := errors.New("invalid")
	m := mocks.NewMockLDAPClient(gomock.NewController(t))
	in := query("and", mgr("equals", "a"))
	m.EXPECT().BuildLDAPQueryFromSpec(gomock.Any(), in).Return("", errInvalid)

	r := &GroupReconciler{LdapConn: m}
	_, err := r.fetchQueryMembers(context.Background(), in, true)
	require.ErrorIs(t, err, errInvalid)
}
