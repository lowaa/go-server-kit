package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/lowaa/go-server-kit/db/migrations"
)

func TestCheckLiveTenantInvariants(t *testing.T) {
	const (
		table  = `CREATE TABLE widgets (id uuid PRIMARY KEY, tenant_id uuid NOT NULL)`
		enable = `ALTER TABLE widgets ENABLE ROW LEVEL SECURITY`
		force  = `ALTER TABLE widgets FORCE ROW LEVEL SECURITY`
		policy = `CREATE POLICY tenant_isolation ON widgets USING (tenant_id IS NOT NULL)`
		global = `CREATE TABLE global_kinds (id uuid PRIMARY KEY)`
	)
	for name, tc := range map[string]struct {
		schema []string
		want   []string
	}{
		"clean": {
			schema: []string{global, table, enable, force, policy},
		},
		"partitioned_parent_passed_over": {
			schema: []string{`CREATE TABLE split (tenant_id uuid) PARTITION BY LIST (tenant_id)`, `CREATE TABLE split_rest PARTITION OF split DEFAULT`},
			want: []string{
				`tenant-scoped table "split_rest" is missing ENABLE ROW LEVEL SECURITY`,
				`tenant-scoped table "split_rest" is missing FORCE ROW LEVEL SECURITY`,
				`tenant-scoped table "split_rest" has no RLS policy`,
			},
		},
		"missing_enable": {
			schema: []string{global, table, force, policy},
			want:   []string{`tenant-scoped table "widgets" is missing ENABLE ROW LEVEL SECURITY`},
		},
		"missing_force": {
			schema: []string{global, table, enable, policy},
			want:   []string{`tenant-scoped table "widgets" is missing FORCE ROW LEVEL SECURITY`},
		},
		"no_policy": {
			schema: []string{global, table, enable, force},
			want:   []string{`tenant-scoped table "widgets" has no RLS policy`},
		},
		"global_with_rls": {
			schema: []string{global, `ALTER TABLE global_kinds ENABLE ROW LEVEL SECURITY`, table, enable, force, policy},
			want:   []string{`global table "global_kinds" has row-level security applied`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			eng := newDatabase(t, "live_check_"+name)
			for _, stmt := range tc.schema {
				mustExec(ctx, t, eng, stmt, stmt)
			}
			assert.Equal(t, tc.want, messages(migrations.CheckLiveTenantInvariants(ctx, eng)))
		})
	}
}

func TestCheckLiveTenantInvariantsReportsAFailedQuery(t *testing.T) {
	eng := newConnectedEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	errs := migrations.CheckLiveTenantInvariants(ctx, eng)
	if assert.Len(t, errs, 1) {
		assert.ErrorIs(t, errs[0], context.Canceled)
	}
}

// messages is errs' texts, nil when there are none.
func messages(errs []error) []string {
	var out []string
	for _, err := range errs {
		out = append(out, err.Error())
	}
	return out
}
