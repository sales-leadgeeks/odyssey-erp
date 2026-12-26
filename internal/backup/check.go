package backup

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// fewest is how many backups of each kind stay, however old they are: when nothing new comes, the old ones are all there is.
const fewest = 3

// Prune removes what is older than it is kept, and what never became whole. It is for storage that cannot do that by
// itself: a server that may delete its backups can lose them to whoever breaks into it.
func (b *Backup) Prune(ctx context.Context) error {
	now := b.now()
	for _, kind := range []string{Hourly, Daily, Monthly} {
		all, err := b.Store.list(ctx, kind)
		if err != nil {
			return err
		}
		kept := 0
		for _, one := range all {
			whole, why := b.Store.whole(ctx, one)
			if why != nil && !errors.Is(why, errNotWhole) {
				return why
			}
			if whole {
				kept++
			}
			if whole && (kept <= fewest || now.Sub(one.At) <= Kept[kind]) || !whole && now.Sub(one.At) <= 2*day {
				continue
			}
			if err := b.Store.remove(ctx, one); err != nil {
				return err
			}
			b.Say("%s: removed", one.Name())
		}
	}
	return nil
}

// Check fails when a backup that should be there is not, or has lost a part. It takes keys that can read the storage and
// nothing else, so that another machine can ask as well.
func Check(ctx context.Context, s *Store, now time.Time) error {
	var missing []error
	for _, kind := range []string{Hourly, Daily, Monthly} {
		all, err := s.list(ctx, kind)
		if err != nil {
			return err
		}
		var newest *Stored
		for i := range all {
			whole, why := s.whole(ctx, all[i])
			if why != nil && !errors.Is(why, errNotWhole) {
				return why
			}
			_, finished := all[i].sizes[indexObject]
			switch {
			case all[i].At.After(now.Add(10 * time.Minute)): // it would hide for a long time that no others come
				missing = append(missing, fmt.Errorf("%s is of a time to come: look at the clock, and remove it", all[i].Name()))
				continue
			case !whole && finished:
				missing = append(missing, why)
				continue
			case !whole:
				continue
			}
			newest = &all[i]
			break
		}
		switch {
		case newest == nil:
			missing = append(missing, fmt.Errorf("there is no %s backup", kind))
		case now.Sub(newest.At) > Late[kind]:
			missing = append(missing, fmt.Errorf("the last %s backup is of %s, %.0f hours ago", kind, newest.At.Format(time.RFC3339), now.Sub(newest.At).Hours()))
		}
	}
	return errors.Join(missing...)
}

// Tell sends an email about a unit that failed.
func Tell(ctx context.Context, m Mail, host, unit string) error {
	if m.Host == "" || m.From == "" || m.To == "" {
		return errors.New("BACKUP_SMTP_HOST, BACKUP_SMTP_FROM and BACKUP_SMTP_TO are not set: nobody is told")
	}
	port, err := strconv.Atoi(m.Port)
	if err != nil {
		return fmt.Errorf("BACKUP_SMTP_PORT: %w", err)
	}
	client := shared.NewMailClient(shared.MailConfig{Host: m.Host, Port: port, From: m.From, Username: m.User, Password: m.Password})
	return client.SendEmail(ctx, m.To, "Odyssey ERP: "+unit+" failed on "+host,
		"<p>"+unit+" failed on "+host+" at "+time.Now().UTC().Format(time.RFC3339)+".</p><p>See what it said: <code>journalctl -u "+unit+" -n 50</code>. Until it works again there may be no new backups.</p>", nil)
}
