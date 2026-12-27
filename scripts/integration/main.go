// Command integration runs every test package that carries the "integration"
// build tag against private clones of a freshly migrated and seeded database.
//
// Suites share ledger rows inside a database, so tests stay serial there and
// parallelism comes from giving each shard its own clone. The database named
// by PG_DSN is only used to connect: nothing in it is read or changed.
//
// A suite that skips fails the run, because a skipped integration test proves
// nothing. The two suites that drive a live server are excluded by name and
// run from their own CI step.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

// liveServerTests need ODYSSEY_E2E_URL and are run by the E2E route sweep.
var liveServerTests = regexp.MustCompile(`^(TestRegressionFlow|TestVisual\w*)$`)

// realisticTests run on a database that also holds the realistic demo data:
// several companies with records of every module.
var realisticTests = regexp.MustCompile(`^TestRealistic`)

// unseededPackages fill a database themselves: they start on one that is migrated and empty.
var unseededPackages = map[string]bool{"./scripts/seed/staging": true}

// dbPrefix names this run's databases, so two runs can share a server.
var dbPrefix = fmt.Sprintf("odyssey_itest_%d_", os.Getpid())

type shard struct {
	name  string
	pkg   string
	tests []string
	data  string // the template this shard runs on
	log   bytes.Buffer
	err   error
}

func main() {
	run := flag.String("run", "", "only run tests matching this regular expression")
	shards := flag.Int("shards", min(runtime.NumCPU(), 6), "clones to spread the largest package over")
	logDir := flag.String("logs", "", "write one log file per shard to this directory")
	timeout := flag.Duration("timeout", 40*time.Minute, "time limit for the whole run")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if err := execute(ctx, *run, *shards, *logDir); err != nil {
		fmt.Fprintln(os.Stderr, "integration:", err)
		os.Exit(1)
	}
}

func execute(ctx context.Context, run string, shardCount int, logDir string) error {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		return errors.New("PG_DSN must name a local PostgreSQL whose user may create databases")
	}
	target, err := url.Parse(dsn)
	if err != nil {
		return errors.New("PG_DSN must be a postgres:// URL")
	}
	if err := requireLocal(target); err != nil {
		return err
	}
	filter, err := regexp.Compile(run)
	if err != nil {
		return err
	}
	packages, err := taggedPackages(".")
	if err != nil {
		return err
	}
	bin, err := os.MkdirTemp("", "odyssey-integration-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(bin) }()

	var work []*shard
	total := 0
	compiled := make([]map[string][]string, len(packages))
	if err := parallel(len(packages), func(i int) error {
		tests, err := compile(ctx, packages[i], bin, filter)
		compiled[i] = map[string][]string{packages[i]: tests}
		return err
	}); err != nil {
		return err
	}
	for i, pkg := range packages {
		tests := compiled[i][pkg]
		total += len(tests)
		var plain, realistic []string
		for _, name := range tests {
			if realisticTests.MatchString(name) {
				realistic = append(realistic, name)
			} else {
				plain = append(plain, name)
			}
		}
		data := "template"
		if unseededPackages[pkg] {
			data = "empty"
		}
		work = append(work, split(pkg, data, plain, shardCount)...)
		work = append(work, split(pkg, "realistic", realistic, shardCount)...)
	}
	if total == 0 {
		return errors.New("no integration test matches")
	}

	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = admin.Close(context.WithoutCancel(ctx)) }()
	dropAbandoned(ctx, admin)
	template := dbPrefix + "template"
	if err := recreate(ctx, admin, template, ""); err != nil {
		return err
	}
	defer drop(ctx, admin, template)
	if err := prepare(ctx, withDatabase(target, template), bin, "migrate-up"); err != nil {
		return err
	}
	if slices.ContainsFunc(work, func(s *shard) bool { return s.data == "empty" }) {
		if err := recreate(ctx, admin, dbPrefix+"empty", template); err != nil {
			return err
		}
		defer drop(ctx, admin, dbPrefix+"empty")
	}
	if err := prepare(ctx, withDatabase(target, template), bin, "seed", "seed-phase4"); err != nil {
		return err
	}
	if slices.ContainsFunc(work, func(s *shard) bool { return s.data == "realistic" }) {
		realistic := dbPrefix + "realistic"
		if err := recreate(ctx, admin, realistic, template); err != nil {
			return err
		}
		defer drop(ctx, admin, realistic)
		if err := prepare(ctx, withDatabase(target, realistic), bin, "seed-realistic"); err != nil {
			return err
		}
	}
	for i, s := range work {
		name := fmt.Sprintf("%s%d", dbPrefix, i)
		if err := recreate(ctx, admin, name, dbPrefix+s.data); err != nil {
			return err
		}
		defer drop(ctx, admin, name)
	}

	start := time.Now()
	var wg sync.WaitGroup
	for i, s := range work {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.err = s.run(ctx, bin, withDatabase(target, fmt.Sprintf("%s%d", dbPrefix, i)))
		}()
	}
	wg.Wait()
	return report(work, logDir, time.Since(start))
}

// requireLocal keeps a mistyped DSN from creating databases on a real server.
func requireLocal(u *url.URL) error {
	for key := range u.Query() {
		switch strings.ToLower(key) {
		case "host", "hostaddr", "service":
			return errors.New("PG_DSN must not override its host in the query")
		}
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return nil
	}
	return errors.New("refusing to run against a PostgreSQL that is not on this machine")
}

func withDatabase(u *url.URL, name string) string {
	c := *u
	c.Path = "/" + name
	return c.String()
}

// taggedPackages lists the directories holding integration-tagged tests.
func taggedPackages(root string) ([]string, error) {
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.HasPrefix(content, []byte("//go:build integration\n")) {
			found["./"+filepath.ToSlash(filepath.Dir(path))] = true
		}
		return nil
	})
	packages := make([]string, 0, len(found))
	for pkg := range found {
		packages = append(packages, pkg)
	}
	sort.Strings(packages)
	return packages, err
}

func binary(bin, pkg string) string {
	return filepath.Join(bin, strings.Trim(strings.ReplaceAll(pkg, "/", "_"), "._")+".test")
}

func compile(ctx context.Context, pkg, bin string, filter *regexp.Regexp) ([]string, error) {
	out, err := exec.CommandContext(ctx, "go", "test", "-c", "-tags", "integration", "-o", binary(bin, pkg), pkg).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("compile %s: %w\n%s", pkg, err, out)
	}
	list := exec.CommandContext(ctx, binary(bin, pkg), "-test.list", ".*")
	list.Dir, list.Env = pkg, testEnv("")
	out, err = list.Output()
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", pkg, err)
	}
	var tests []string
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		if name := scanner.Text(); strings.HasPrefix(name, "Test") && filter.MatchString(name) && !liveServerTests.MatchString(name) {
			tests = append(tests, name)
		}
	}
	return tests, scanner.Err()
}

// split deals tests out round-robin, at least three to a database.
func split(pkg, data string, tests []string, shards int) []*shard {
	if len(tests) == 0 {
		return nil
	}
	n := max(1, min(shards, len(tests)/3))
	out := make([]*shard, n)
	for i := range out {
		out[i] = &shard{pkg: pkg, data: data, name: fmt.Sprintf("%s#%s%d", pkg, strings.TrimPrefix(data, "template"), i)}
	}
	for i, name := range tests {
		out[i%n].tests = append(out[i%n].tests, name)
	}
	return out
}

func (s *shard) run(ctx context.Context, bin, dsn string) error {
	cmd := exec.CommandContext(ctx, binary(bin, s.pkg), "-test.v", "-test.count=1", "-test.run", "^("+strings.Join(s.tests, "|")+")$")
	cmd.Dir, cmd.Env = s.pkg, testEnv(dsn)
	cmd.Stdout, cmd.Stderr = &s.log, &s.log
	return cmd.Run()
}

// testEnv points the suites at their clone and away from any real service.
func testEnv(dsn string) []string {
	// PGTZ gives the pools that suites open themselves the calendar that those of the program have (internal/platform/db).
	return append(os.Environ(), "PG_DSN="+dsn, "STAGING_SEED_PG_DSN="+dsn, "PGTZ=Asia/Jakarta", "ODYSSEY_PG_DSN=", "ODYSSEY_TEST_MODE=1", "GOTENBERG_URL=http://127.0.0.1:0", "ODYSSEY_E2E_URL=")
}

// prepare runs targets of the Makefile on a database. files is where the demonstration data writes its own.
func prepare(ctx context.Context, dsn, files string, targets ...string) error {
	for _, target := range targets {
		cmd := exec.CommandContext(ctx, "make", target)
		cmd.Env = append(os.Environ(), "PG_DSN="+dsn, "APP_ENV=development", "DOCUMENT_STORAGE_DIR="+filepath.Join(files, "documents"), "BOARD_PACK_STORAGE="+filepath.Join(files, "board-packs"))
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("make %s: %w\n%s", target, err, out)
		}
	}
	return nil
}

func recreate(ctx context.Context, admin *pgx.Conn, name, template string) error {
	id := pgx.Identifier{name}.Sanitize()
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+id+" WITH (FORCE)"); err != nil {
		return err
	}
	statement := "CREATE DATABASE " + id
	if template != "" {
		statement += " TEMPLATE " + pgx.Identifier{template}.Sanitize()
	}
	_, err := admin.Exec(ctx, statement)
	return err
}

var ownDatabase = regexp.MustCompile(`^odyssey_itest_([0-9]+)_`)

// dropAbandoned removes the databases of runs that were killed before they
// could clean up: those named after a process that no longer exists.
func dropAbandoned(ctx context.Context, admin *pgx.Conn) {
	rows, err := admin.Query(ctx, `SELECT datname FROM pg_database WHERE datname LIKE 'odyssey\_itest\_%'`)
	if err != nil {
		return
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	for _, name := range names {
		m := ownDatabase.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		pid, err := strconv.Atoi(m[1])
		if err == nil && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			drop(ctx, admin, name)
		}
	}
}

func drop(ctx context.Context, admin *pgx.Conn, name string) {
	_, _ = admin.Exec(context.WithoutCancel(ctx), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
}

func parallel(n int, fn func(int) error) error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = fn(i)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

var resultLine = regexp.MustCompile(`(?m)^\s*--- (PASS|FAIL|SKIP): (\S+)`)

func report(work []*shard, logDir string, elapsed time.Duration) error {
	passed, failed := 0, 0
	for _, s := range work {
		bad, seen := s.err != nil, 0
		for _, m := range resultLine.FindAllStringSubmatch(s.log.String(), -1) {
			topLevel := !strings.Contains(m[2], "/")
			if topLevel {
				seen++
			}
			switch {
			case m[1] != "PASS":
				bad = true
				failed++
				fmt.Printf("%s %s (%s)\n", m[1], m[2], s.pkg)
			case topLevel:
				passed++
			}
		}
		if seen != len(s.tests) {
			bad = true
			fmt.Printf("INCOMPLETE %s: %d of %d tests reported a result (%v)\n", s.name, seen, len(s.tests), s.err)
		}
		if logDir != "" {
			if err := os.MkdirAll(logDir, 0o755); err != nil {
				return err
			}
			file := strings.Trim(strings.NewReplacer("/", "_", "#", "-").Replace(s.name), "._") + ".log"
			if err := os.WriteFile(filepath.Join(logDir, file), s.log.Bytes(), 0o600); err != nil {
				return err
			}
		}
		if bad {
			failed = max(failed, 1)
			fmt.Printf("===== %s =====\n%s\n", s.name, s.log.String())
		}
	}
	fmt.Printf("integration: %d passed, %d failed or skipped in %s over %d databases\n", passed, failed, elapsed.Round(time.Second), len(work))
	if failed > 0 {
		return errors.New("suites failed")
	}
	return nil
}
