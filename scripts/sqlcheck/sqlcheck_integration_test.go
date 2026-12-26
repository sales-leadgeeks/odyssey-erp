//go:build integration

package sqlcheck

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// maxDynamic is how many statements are assembled at run time and therefore
// not checked here. Lower it when one becomes static; raising it needs a test
// that runs the new statement.
const maxDynamic = 93

// TestStaticSQLPlansAgainstTheSchema: a statement naming a column that does not exist, or one that PostgreSQL refuses
// for another reason, compiles fine and only fails for the first user who reaches it.
func TestStaticSQLPlansAgainstTheSchema(t *testing.T) {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, `SET plan_cache_mode = force_generic_plan`)
	require.NoError(t, err)

	statements, dynamic, err := Collect(filepath.Join("..", ".."))
	require.NoError(t, err)
	places := make([]string, len(dynamic))
	for i, s := range dynamic {
		places[i] = s.Where()
	}
	t.Logf("%d statements checked; %d assembled at run time are not:\n%s", len(statements), len(dynamic), strings.Join(places, "\n"))
	require.LessOrEqual(t, len(dynamic), maxDynamic, "more dynamic SQL than before")
	require.Greater(t, len(statements), 1500, "the collector finds the module's statements")
	var broken []string
	for i, s := range statements {
		name := fmt.Sprintf("check_%d", i)
		description, err := conn.Prepare(ctx, name, s.SQL)
		if err == nil {
			// EXPLAIN of a prepared statement plans it without running it,
			// which is where FOR UPDATE on an outer join is refused.
			call := name
			if n := len(description.ParamOIDs); n > 0 {
				call += "(" + strings.TrimSuffix(strings.Repeat("NULL,", n), ",") + ")"
			}
			_, err = conn.Exec(ctx, "EXPLAIN EXECUTE "+call)
			_, _ = conn.Exec(ctx, "DEALLOCATE "+name)
		}
		if err != nil {
			broken = append(broken, fmt.Sprintf("%s: %v", s.Where(), err))
		}
	}
	sort.Strings(broken)
	require.Empty(t, broken, "%d of %d statements do not plan:\n%s", len(broken), len(statements), strings.Join(broken, "\n"))
}
