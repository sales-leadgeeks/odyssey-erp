// Command odyssey-backup backs an installation up, watches that it does, and brings it back. See
// docs/guides/backup-and-restore.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/backup"
)

const usage = `odyssey-backup run hourly|daily
odyssey-backup list
odyssey-backup check
odyssey-backup prune
odyssey-backup failed <unit>
odyssey-backup restore --from daily/… --identity FILE --database NAME [--overwrite] [--owner ROLE]
                       [--documents DIR --board-packs DIR] [--env-file FILE]
odyssey-backup verify [--documents DIR] [--board-packs DIR] [--env-file FILE]
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "odyssey-backup:", err)
		stop()
		os.Exit(1)
	}
}

func say(format string, args ...any) { fmt.Printf(format+"\n", args...) }

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("say what to do")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	var r backup.Restore
	switch args[0] {
	case "restore":
		flags.StringVar(&r.From, "from", "", "the backup, as `kind/time`")
		flags.StringVar(&r.Identity, "identity", "", "`file` with the private key")
		flags.StringVar(&r.Database, "database", "", "`name` of the target, the same as in PGDATABASE")
		flags.BoolVar(&r.Overwrite, "overwrite", false, "lose what the target holds")
		flags.StringVar(&r.Owner, "owner", "", "`role` that owns the tables, if not that of the backup")
		fallthrough
	case "verify":
		flags.StringVar(&r.Documents, "documents", "", "`directory` of the documents")
		flags.StringVar(&r.BoardPacks, "board-packs", "", "`directory` of the board packs")
		flags.StringVar(&r.EnvFile, "env-file", "", "`file` with the environment of the application")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if args[0] == "verify" { // needs no storage
		return backup.Verify(ctx, backup.Expected{Documents: r.Documents, BoardPacks: r.BoardPacks, EnvFile: r.EnvFile}, say)
	}
	config, err := backup.FromEnv()
	if args[0] == "failed" { // also when the rest of the configuration is what failed
		host, _ := os.Hostname()
		return backup.Tell(ctx, config.Mail, host, flags.Arg(0))
	}
	if err != nil {
		return err
	}
	store, err := backup.NewStore(ctx, config)
	if err != nil {
		return err
	}
	switch args[0] {
	case "run":
		return backup.New(config, store, say).Run(ctx, flags.Arg(0))
	case "list":
		for _, kind := range []string{backup.Hourly, backup.Daily, backup.Monthly} {
			all, err := store.List(ctx, kind)
			if err != nil {
				return err
			}
			for _, one := range all {
				say("%s  %d bytes", one.Name(), one.Size)
			}
		}
		return nil
	case "check":
		return backup.Check(ctx, store, time.Now())
	case "prune":
		return backup.New(config, store, say).Prune(ctx)
	case "restore":
		return r.Run(ctx, store, say)
	}
	fmt.Fprint(os.Stderr, usage)
	return errors.New("unknown: " + args[0])
}
