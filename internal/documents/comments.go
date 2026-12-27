package documents

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrCommentEmpty   = errors.New("documents: comment without text")
	ErrCommentGone    = errors.New("documents: comment does not exist, or not on this version")
	ErrCommentSettled = errors.New("documents: comment is settled")
	ErrCommentsFull   = errors.New("documents: version has as many comments as a page can show")
	ErrPlace          = errors.New("documents: page or place is not valid")
)

func init() {
	for err, message := range map[error]string{
		ErrCommentEmpty:   "Tuliskan komentarnya / Write the comment",
		ErrCommentGone:    "Komentar tidak ditemukan / Comment not found",
		ErrCommentSettled: "Komentar ini sudah selesai; buka lagi dahulu / This comment is settled; open it again first",
		ErrCommentsFull:   "Versi ini sudah memiliki 500 komentar; unggah versi baru / This version has 500 comments already; upload a new version",
		ErrPlace:          "Nomor halaman tidak valid, atau tempatnya lebih dari 200 huruf / The page is not valid, or the place is longer than 200 letters",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// mostComments a version has with their answers. Its page shows them all, and sends them again when one changes.
const mostComments = 500

// Comment is a comment on a version, or an answer to one.
type Comment struct {
	ID        int64
	Page      int    // zero for none
	Place     string // such as a clause
	Body      string
	Writer    string
	WrittenAt time.Time
	SettledBy string // empty while it is open
	SettledAt *time.Time
	Answers   []Comment
}

// CommentsOn lists the comments on a version: what is open first, then what is settled, each from the oldest.
func (s *Service) CommentsOn(ctx context.Context, companyID, versionID int64) (open, settled []Comment, err error) {
	rows, err := s.repo.pool.Query(ctx, `SELECT c.id,COALESCE(c.answers,0),COALESCE(c.page,0),c.place,c.body,COALESCE(NULLIF(w.name,''),w.email),c.written_at,COALESCE(NULLIF(u.name,''),u.email,''),c.settled_at
		FROM document_comments c JOIN users w ON w.id=c.written_by LEFT JOIN users u ON u.id=c.settled_by WHERE c.document_version_id=$1 AND c.company_id=$2 ORDER BY c.id`, versionID, companyID)
	if err != nil {
		return nil, nil, err
	}
	var all []Comment
	at := map[int64]int{}
	var comment Comment
	var answers int64
	_, err = pgx.ForEachRow(rows, []any{&comment.ID, &answers, &comment.Page, &comment.Place, &comment.Body, &comment.Writer, &comment.WrittenAt, &comment.SettledBy, &comment.SettledAt}, func() error {
		if answers != 0 { // a later row than what it answers
			all[at[answers]].Answers = append(all[at[answers]].Answers, comment)
			return nil
		}
		at[comment.ID] = len(all)
		all = append(all, comment)
		return nil
	})
	for _, comment := range all {
		if comment.SettledAt == nil {
			open = append(open, comment)
		} else {
			settled = append(settled, comment)
		}
	}
	return open, settled, err
}

// NewComment is a comment to add. Answers is the comment that it answers, or zero.
type NewComment struct {
	Answers     int64
	Page        int
	Place, Body string
}

// Comment adds a comment to a version.
func (s *Service) Comment(ctx context.Context, companyID, versionID, actorID int64, in NewComment) error {
	in.Body, in.Place = strings.TrimSpace(in.Body), strings.TrimSpace(in.Place)
	if in.Answers != 0 {
		in.Page, in.Place = 0, ""
	}
	switch {
	case in.Body == "":
		return ErrCommentEmpty
	case utf8.RuneCountInString(in.Body) > mostLetters:
		return ErrTextTooLong
	case in.Page < 0 || in.Page > 1_000_000 || utf8.RuneCountInString(in.Place) > 200:
		return ErrPlace
	}
	return s.onComments(ctx, companyID, versionID, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		var count int
		var found, settled bool
		if err := tx.QueryRow(ctx, `SELECT COUNT(*),COALESCE(BOOL_OR(id=$3 AND answers IS NULL),FALSE),COALESCE(BOOL_OR(id=$3 AND settled_at IS NOT NULL),FALSE) FROM document_comments WHERE document_version_id=$1 AND company_id=$2`, versionID, companyID, in.Answers).Scan(&count, &found, &settled); err != nil {
			return err
		}
		switch {
		case count >= mostComments:
			return ErrCommentsFull
		case in.Answers != 0 && !found:
			return ErrCommentGone
		case settled:
			return ErrCommentSettled
		}
		_, err := tx.Exec(ctx, `INSERT INTO document_comments(company_id,document_version_id,answers,page,place,body,written_by) VALUES($1,$2,NULLIF($3::bigint,0),NULLIF($4::int,0),$5,$6,$7)`, companyID, versionID, in.Answers, in.Page, in.Place, in.Body, actorID)
		return err
	})
}

// Settle closes a comment that nothing is left to do about, or opens it again. It returns the version of the comment.
func (s *Service) Settle(ctx context.Context, companyID, documentID, commentID, actorID int64, settled bool) (versionID int64, err error) {
	err = s.repo.pool.QueryRow(ctx, `SELECT v.id FROM document_comments c JOIN document_versions v ON v.id=c.document_version_id WHERE c.id=$1 AND c.company_id=$2 AND v.document_id=$3 AND c.answers IS NULL`, commentID, companyID, documentID).Scan(&versionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrCommentGone
	}
	if err != nil {
		return 0, err
	}
	return versionID, s.onComments(ctx, companyID, versionID, func(tx pgx.Tx) error {
		// Whoever comes second changes nothing: the first has settled it.
		done, err := tx.Exec(ctx, `UPDATE document_comments SET settled_at=CASE WHEN $3 THEN COALESCE(settled_at,NOW()) END,settled_by=CASE WHEN $3 THEN COALESCE(settled_by,$4) END WHERE id=$1 AND company_id=$2`, commentID, companyID, settled, actorID)
		if err == nil && done.RowsAffected() == 0 {
			err = ErrCommentGone
		}
		return err
	})
}

// onComments changes the comments of a version, one after the other, and not while it is being disposed of.
func (s *Service) onComments(ctx context.Context, companyID, versionID int64, change func(tx pgx.Tx) error) error {
	return s.repo.InTx(ctx, func(repo *Repository) error {
		_, archived, err := repo.LockVersionStatus(ctx, companyID, versionID)
		if err != nil {
			return err
		}
		if archived {
			return ErrArchived
		}
		tx := repo.db.(pgx.Tx)
		var disposed bool
		if err := tx.QueryRow(ctx, `SELECT disposed_at IS NOT NULL FROM document_versions WHERE id=$1 AND company_id=$2`, versionID, companyID).Scan(&disposed); err != nil {
			return err
		}
		if disposed {
			return ErrDisposed
		}
		return change(tx)
	})
}
