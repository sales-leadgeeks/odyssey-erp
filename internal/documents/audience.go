package documents

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Audience knows who looks at a document now. It is kept in Redis, as the sessions are, so all processes of the web
// application know the same.
type Audience struct{ client *redis.Client }

// NewAudience keeps the audience of documents in Redis.
func NewAudience(client *redis.Client) *Audience { return &Audience{client: client} }

// presentFor is how long somebody counts as there after their page has last asked. A page asks at least every 15
// seconds.
const presentFor = 40 * time.Second

// One step and one clock, that of Redis.
var join = redis.NewScript(`local now = tonumber(redis.call('TIME')[1])
redis.call('ZADD', KEYS[1], now, ARGV[1])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now - ARGV[2])
redis.call('EXPIRE', KEYS[1], ARGV[2])
return redis.call('ZRANGE', KEYS[1], 0, 99)`)

// ShowAudience lets people see who else looks at a document.
func (s *Service) ShowAudience(audience *Audience) { s.audience = audience }

// Join notes that the viewer looks at a document, and returns the names of the others who do.
func (s *Service) Join(ctx context.Context, viewer Viewer, documentID int64) ([]string, error) {
	if s.audience == nil {
		return nil, nil
	}
	key := "documents:audience:" + strconv.FormatInt(viewer.CompanyID, 10) + ":" + strconv.FormatInt(documentID, 10)
	there, err := join.Run(ctx, s.audience.client, []string{key}, viewer.UserID, int(presentFor.Seconds())).Int64Slice()
	if err != nil || len(there) < 2 {
		return nil, err
	}
	rows, err := s.repo.pool.Query(ctx, `SELECT COALESCE(NULLIF(name,''),email) FROM users WHERE id=ANY($1) AND id<>$2 AND is_active ORDER BY 1,id`, there, viewer.UserID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// QuestionsAtOnce is how many open pages this process answers at a time: with a quarter of its connections to the
// database, so that pages that follow what others do never keep anybody from their work.
func (s *Service) QuestionsAtOnce() int {
	if s == nil || s.repo == nil || s.repo.pool == nil {
		return 1
	}
	return max(1, int(s.repo.pool.Config().MaxConns)/4)
}
