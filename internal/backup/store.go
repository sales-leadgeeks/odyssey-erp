package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// stamp is how a backup is named after the moment at which it began.
const stamp = "2006-01-02T15-04-05Z"

// The objects of a backup. The index is written last: without it, or when an object is not as large as it says, there is no
// backup. It is not encrypted, so that the server, which cannot read the rest, can look at what is there.
const (
	databaseObject = "database.dump.age"
	filesObject    = "files.tar.age"
	manifestObject = "manifest.json.age"
	indexObject    = "index.json"
)

// Store is where backups are.
type Store struct {
	client *s3.Client
	bucket string
	prefix string
	part   func(number int32) int // bytes of a part of an upload
}

// partSize grows, as an upload has at most 10,000 parts: 32 GB in the first thousand, and terabytes in all.
func partSize(number int32) int {
	switch {
	case number <= 1000:
		return 32 << 20
	case number <= 3000:
		return 128 << 20
	}
	return 512 << 20
}

// NewStore connects to the storage. Its keys come from the environment.
func NewStore(ctx context.Context, c Config) (*Store, error) {
	loaded, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(c.Region))
	if err != nil {
		return nil, err
	}
	client := s3.NewFromConfig(loaded, func(o *s3.Options) {
		if c.Endpoint != "" {
			o.BaseEndpoint, o.UsePathStyle = aws.String(c.Endpoint), true
			// Not every storage of this kind knows the newer checksums. What is stored is authenticated by its encryption.
			o.RequestChecksumCalculation, o.ResponseChecksumValidation = aws.RequestChecksumCalculationWhenRequired, aws.ResponseChecksumValidationWhenRequired
		}
	})
	return &Store{client: client, bucket: c.Bucket, prefix: c.Prefix, part: func(number int32) int {
		if c.PartMB > 0 {
			return c.PartMB << 20
		}
		return partSize(number)
	}}, nil
}

// put stores what it reads, of any length, and returns how much that was. Nothing is there under the key unless all of it was read.
func (s *Store) put(ctx context.Context, key string, from io.Reader) (size int64, err error) {
	begun, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key)})
	if err != nil {
		return 0, fmt.Errorf("begin to store %s: %w", key, err)
	}
	defer func() {
		if err != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if _, left := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &s.bucket, Key: begun.Key, UploadId: begun.UploadId}); left != nil {
				err = errors.Join(err, fmt.Errorf("parts of %s stay in the storage: %w", key, left))
			}
		}
	}()
	var parts []types.CompletedPart
	var buffer []byte
	for number := int32(1); ; number++ {
		if size := s.part(number); len(buffer) != size {
			buffer = make([]byte, size)
		}
		n, read := io.ReadFull(from, buffer)
		if read != nil && !errors.Is(read, io.EOF) && !errors.Is(read, io.ErrUnexpectedEOF) {
			return size, read
		}
		if n > 0 || number == 1 {
			stored, err := s.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: &s.bucket, Key: begun.Key, UploadId: begun.UploadId, PartNumber: aws.Int32(number), Body: bytes.NewReader(buffer[:n])})
			if err != nil {
				return size, fmt.Errorf("store part %d of %s: %w", number, key, err)
			}
			parts = append(parts, types.CompletedPart{ETag: stored.ETag, PartNumber: aws.Int32(number)})
			size += int64(n)
		}
		if read != nil {
			break
		}
	}
	if _, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &s.bucket, Key: begun.Key, UploadId: begun.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}); err != nil {
		return size, fmt.Errorf("finish storing %s: %w", key, err)
	}
	return size, nil
}

func (s *Store) get(ctx context.Context, key string) (io.ReadCloser, error) {
	object, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key)})
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", key, err)
	}
	return object.Body, nil
}

// Stored is a backup in the storage.
type Stored struct {
	Kind  string
	At    time.Time
	Size  int64
	keys  []string
	sizes map[string]int64 // of its objects, as the storage says
}

// Name is what a backup is called when it is brought back.
func (b Stored) Name() string { return b.Kind + "/" + b.At.UTC().Format(stamp) }

// List returns the backups of a kind that are complete, the newest first.
func (s *Store) List(ctx context.Context, kind string) (whole []Stored, err error) {
	all, err := s.list(ctx, kind)
	for _, b := range all {
		complete, why := s.whole(ctx, b)
		if why != nil && !errors.Is(why, errNotWhole) {
			return nil, why
		}
		if complete {
			whole = append(whole, b)
		}
	}
	return whole, err
}

var errNotWhole = errors.New("the backup is not whole")

// whole compares the objects of a backup with its index.
func (s *Store) whole(ctx context.Context, b Stored) (bool, error) {
	if _, there := b.sizes[indexObject]; !there {
		return false, fmt.Errorf("%w: %s has no index", errNotWhole, b.Name())
	}
	body, err := s.get(ctx, b.Name()+"/"+indexObject)
	if err != nil {
		return false, err
	}
	defer func() { _ = body.Close() }()
	var index map[string]int64
	if err := json.NewDecoder(io.LimitReader(body, 1<<16)).Decode(&index); err != nil {
		return false, fmt.Errorf("%w: the index of %s: %w", errNotWhole, b.Name(), err)
	}
	if index[databaseObject] == 0 || index[manifestObject] == 0 || index[filesObject] == 0 && b.Kind != Hourly {
		return false, fmt.Errorf("%w: the index of %s does not name all parts", errNotWhole, b.Name())
	}
	for name, size := range index {
		if got, there := b.sizes[name]; !there || got != size {
			return false, fmt.Errorf("%w: %s of %s has %d bytes in the storage, and should have %d", errNotWhole, name, b.Name(), got, size)
		}
	}
	return true, nil
}

// find returns one backup, with an error that says what is wrong with it.
func (s *Store) find(ctx context.Context, kind string, at time.Time) (Stored, error) {
	all, err := s.list(ctx, kind)
	if err != nil {
		return Stored{}, err
	}
	for _, b := range all {
		if b.At.Equal(at) {
			_, err := s.whole(ctx, b)
			return b, err
		}
	}
	return Stored{}, fmt.Errorf("there is no backup %s in the storage", Stored{Kind: kind, At: at}.Name())
}

func (s *Store) list(ctx context.Context, kind string) (all []Stored, err error) {
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: aws.String(s.prefix + kind + "/")})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list the %s backups: %w", kind, err)
		}
		for _, object := range page.Contents {
			when, name, _ := strings.Cut(strings.TrimPrefix(aws.ToString(object.Key), s.prefix+kind+"/"), "/")
			at, err := time.Parse(stamp, when)
			if err != nil {
				continue // not ours
			}
			if n := len(all); n == 0 || !all[n-1].At.Equal(at) {
				all = append(all, Stored{Kind: kind, At: at, sizes: map[string]int64{}})
			}
			last := &all[len(all)-1]
			last.Size += aws.ToInt64(object.Size)
			last.keys = append(last.keys, aws.ToString(object.Key))
			last.sizes[name] = aws.ToInt64(object.Size)
		}
	}
	slices.SortFunc(all, func(a, b Stored) int { return b.At.Compare(a.At) })
	return all, nil
}

// remove deletes a backup, its index first: half of one is none.
func (s *Store) remove(ctx context.Context, b Stored) error {
	slices.SortStableFunc(b.keys, func(x, y string) int {
		index := func(key string) int {
			if strings.HasSuffix(key, "/"+indexObject) {
				return 0
			}
			return 1
		}
		return index(x) - index(y)
	})
	for _, key := range b.keys {
		if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: aws.String(key)}); err != nil {
			return fmt.Errorf("remove %s: %w", b.Name(), err)
		}
	}
	return nil
}
