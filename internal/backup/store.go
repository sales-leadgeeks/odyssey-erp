package backup

import (
	"bytes"
	"context"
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

// The objects of a backup. The manifest is written last: without it there is no backup.
const (
	databaseObject = "database.dump.age"
	filesObject    = "files.tar.age"
	manifestObject = "manifest.json.age"
)

// Store is where backups are.
type Store struct {
	client *s3.Client
	bucket string
	prefix string
	part   int // bytes of a part of an upload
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
	return &Store{client: client, bucket: c.Bucket, prefix: c.Prefix, part: 32 << 20}, nil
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
	buffer := make([]byte, s.part)
	for number := int32(1); ; number++ {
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
	Kind string
	At   time.Time
	Size int64
	keys []string
	done bool // the manifest is there
}

// Name is what a backup is called when it is brought back.
func (b Stored) Name() string { return b.Kind + "/" + b.At.UTC().Format(stamp) }

// List returns the backups of a kind that are complete, the newest first.
func (s *Store) List(ctx context.Context, kind string) ([]Stored, error) {
	all, err := s.list(ctx, kind)
	return slices.DeleteFunc(all, func(b Stored) bool { return !b.done }), err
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
				all = append(all, Stored{Kind: kind, At: at})
			}
			last := &all[len(all)-1]
			last.Size += aws.ToInt64(object.Size)
			last.keys = append(last.keys, aws.ToString(object.Key))
			last.done = last.done || name == manifestObject
		}
	}
	slices.SortFunc(all, func(a, b Stored) int { return b.At.Compare(a.At) })
	return all, nil
}

// remove deletes a backup, its manifest first: half of one is none.
func (s *Store) remove(ctx context.Context, b Stored) error {
	slices.SortStableFunc(b.keys, func(x, y string) int {
		manifest := func(key string) int {
			if strings.HasSuffix(key, "/"+manifestObject) {
				return 0
			}
			return 1
		}
		return manifest(x) - manifest(y)
	})
	for _, key := range b.keys {
		if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: aws.String(key)}); err != nil {
			return fmt.Errorf("remove %s: %w", b.Name(), err)
		}
	}
	return nil
}
