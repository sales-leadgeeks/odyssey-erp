package main

import (
	"bytes"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRequireLocal(t *testing.T) {
	for dsn, ok := range map[string]bool{
		"postgres://u:p@127.0.0.1:5432/db?sslmode=disable":     true,
		"postgres://u:p@localhost/db":                          true,
		"postgres://u:p@[::1]:5432/db":                         true,
		"postgres://u:p@db.example.test/db":                    false,
		"postgres://u:p@localhost/db?host=db.example.test":     false,
		"postgres://u:p@localhost/db?HOSTADDR=192.0.2.1":       false,
		"postgres://127.0.0.1:p@db.example.test/db":            false,
		"postgres://u:p@localhost.example.test/db?sslmode=off": false,
	} {
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		require.Equal(t, ok, requireLocal(u) == nil, dsn)
	}
}

func TestSplitKeepsEveryTest(t *testing.T) {
	var names []string
	for i := range 61 {
		names = append(names, string(rune('A'+i)))
	}
	seen := 0
	shards := split("./tests/e2e", "template", names, 4)
	require.Len(t, shards, 4)
	for _, s := range shards {
		seen += len(s.tests)
		require.Equal(t, "./tests/e2e", s.pkg, "a database is of one package: tests of migrations step back, which some refuse on the data of others")
	}
	require.Equal(t, len(names), seen)
	require.Len(t, split("./internal/crm", "template", names[:5], 4), 1)
	require.Empty(t, split("./internal/crm", "template", nil, 4))
}

func TestReportFailsOnAnythingButAPass(t *testing.T) {
	for name, tc := range map[string]struct {
		log  string
		err  error
		pass bool
	}{
		"pass":          {log: "--- PASS: TestA (0.00s)\n", pass: true},
		"fail":          {log: "--- FAIL: TestA (0.00s)\n", err: errors.New("exit 1")},
		"skip":          {log: "--- SKIP: TestA (0.00s)\n"},
		"skipped child": {log: "--- PASS: TestA (0.00s)\n    --- SKIP: TestA/x (0.00s)\n"},
		"crash":         {log: "panic: boom\n", err: errors.New("exit 2")},
		"silent":        {log: ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := &shard{pkg: "./p", name: "./p#0", tests: []string{"TestA"}, log: *bytes.NewBufferString(tc.log), err: tc.err}
			err := report([]*shard{s}, "", time.Second)
			require.Equal(t, tc.pass, err == nil)
		})
	}
}
