package backup

import (
	"crypto/md5" // #nosec G501 -- what the protocol calls an ETag
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// bucket is as much of S3 as a backup uses, in memory.
type bucket struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	parts   map[string]map[string][]byte
	refuse  func(r *http.Request) bool
	lose    string // the end of names of which it says that they are stored, and forgets them
}

func newBucket(t *testing.T) *bucket {
	b := &bucket{objects: map[string][]byte{}, parts: map[string]map[string][]byte{}}
	b.Server = httptest.NewServer(b)
	t.Cleanup(b.Close)
	return b
}

func (b *bucket) names(prefix string) (all []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(b.objects)) {
		if strings.HasPrefix(name, prefix) {
			all = append(all, name)
		}
	}
	return all
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	query, upload := r.URL.Query(), r.URL.Query().Get("uploadId")
	body, _ := io.ReadAll(r.Body)
	answer := func(value any) {
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(value)
	}
	switch {
	case b.refuse != nil && b.refuse(r):
		http.Error(w, "<Error><Code>AccessDenied</Code><Message>no</Message></Error>", http.StatusForbidden)
	case r.Method == http.MethodPost && query.Has("uploads"):
		upload = fmt.Sprint(len(b.parts) + 1)
		b.parts[upload] = map[string][]byte{}
		answer(struct {
			XMLName               xml.Name `xml:"InitiateMultipartUploadResult"`
			Bucket, Key, UploadId string
		}{Key: key, UploadId: upload})
	case r.Method == http.MethodPut && upload != "":
		b.parts[upload][query.Get("partNumber")] = body
		sum := md5.Sum(body) // #nosec G401
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
	case r.Method == http.MethodPost && upload != "":
		var whole []byte
		for i := 1; i <= len(b.parts[upload]); i++ {
			whole = append(whole, b.parts[upload][fmt.Sprint(i)]...)
		}
		if b.lose == "" || !strings.HasSuffix(key, b.lose) {
			b.objects[key] = whole
		}
		delete(b.parts, upload)
		answer(struct {
			XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
			Key     string
		}{Key: key})
	case r.Method == http.MethodDelete:
		if upload != "" {
			delete(b.parts, upload)
		} else {
			delete(b.objects, key)
		}
		w.WriteHeader(http.StatusNoContent)
	case query.Get("list-type") == "2":
		type content struct {
			Key  string
			Size int
		}
		listed := struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			IsTruncated bool
			Contents    []content
		}{}
		for _, name := range slices.Sorted(maps.Keys(b.objects)) {
			if strings.HasPrefix(name, query.Get("prefix")) {
				listed.Contents = append(listed.Contents, content{name, len(b.objects[name])})
			}
		}
		answer(listed)
	case r.Method == http.MethodGet && b.objects[key] != nil:
		_, _ = w.Write(b.objects[key])
	default:
		http.Error(w, "<Error><Code>NoSuchKey</Code><Message>no such key</Message></Error>", http.StatusNotFound)
	}
}

func (b *bucket) store(t *testing.T) *Store {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	s, err := NewStore(t.Context(), Config{Endpoint: b.URL, Region: "us-east-1", Bucket: "backups", Prefix: "erp/"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestPruneAndCheck: what is old goes, except the last ones, and somebody is told when nothing new comes.
func TestPruneAndCheck(t *testing.T) {
	b := newBucket(t)
	s := b.store(t)
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	put := func(kind string, age time.Duration, objects ...string) string {
		name := Stored{Kind: kind, At: now.Add(-age)}.Name()
		for _, object := range objects {
			b.objects["erp/"+name+"/"+object] = []byte("x")
			if object == indexObject {
				b.objects["erp/"+name+"/"+object] = []byte(`{"database.dump.age":1,"manifest.json.age":1,"files.tar.age":1}`)
			}
		}
		return name
	}
	whole := []string{databaseObject, filesObject, manifestObject, indexObject}
	if err := Check(t.Context(), s, now); err == nil || strings.Count(err.Error(), "there is no") != 3 {
		t.Fatalf("Check() = %v, want three kinds missing", err)
	}
	for _, age := range []time.Duration{time.Hour, 6 * day, 8 * day, 9 * day} { // the third is old, and one of the last three
		put(Hourly, age, whole...)
	}
	put(Hourly, 3*day, databaseObject) // never became whole
	put(Hourly, day, databaseObject)   // may still be on its way
	put(Daily, time.Hour, whole...)
	put(Monthly, 400*day, whole...)
	b.objects["erp/hourly/notes.txt"] = []byte("somebody's")
	if err := (&Backup{Store: s, Say: t.Logf, now: func() time.Time { return now }}).Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := len(b.names("erp/hourly/")); got != 3*4+1+1 {
		t.Errorf("%d hourly objects are left: %v", got, b.names("erp/hourly/"))
	}
	if len(b.names("erp/monthly/")) != 4 || len(b.names("erp/daily/")) != 4 {
		t.Error("the last ones stay, however old")
	}
	err := Check(t.Context(), s, now)
	if err == nil || strings.Contains(err.Error(), "hourly") || strings.Contains(err.Error(), "daily") || !strings.Contains(err.Error(), "the last monthly backup") {
		t.Errorf("Check() = %v, want the monthly one only", err)
	}
	if err := Check(t.Context(), s, now.Add(2*time.Hour)); err == nil || !strings.Contains(err.Error(), "the last hourly backup") {
		t.Errorf("Check() = %v, want the hourly one as well", err)
	}

	// A clock that was ahead once must not hide for a year that nothing comes.
	early := put(Hourly, -365*day, whole...)
	if err := Check(t.Context(), s, now.Add(200*day)); err == nil || !strings.Contains(err.Error(), early+" is of a time to come") || !strings.Contains(err.Error(), "the last hourly backup") {
		t.Errorf("Check() = %v, want the date to come, and the last real one", err)
	}
	delete(b.objects, "erp/"+early+"/"+indexObject)

	// The storage loses a part, or shortens it.
	newest := put(Daily, 0, whole...)
	delete(b.objects, "erp/"+newest+"/"+databaseObject)
	if err := Check(t.Context(), s, now); err == nil || !strings.Contains(err.Error(), "database.dump.age of "+newest+" has 0 bytes in the storage, and should have 1") {
		t.Errorf("Check() = %v, want the dump that is gone", err)
	}
	if all, err := s.List(t.Context(), Daily); err != nil || len(all) != 1 || all[0].Name() == newest {
		t.Errorf("List() = %v, %v, want the older one alone", all, err)
	}
}

// TestPartsGrow, as an upload has at most 10,000 of them.
func TestPartsGrow(t *testing.T) {
	var all int64
	for number := int32(1); number <= 10_000; number++ {
		all += int64(partSize(number))
	}
	if first := partSize(1); first != 32<<20 || all < 3<<40 {
		t.Errorf("the first part has %d bytes and all have %d", first, all)
	}
}

// TestConfiguration refuses what would leave backups open, or nobody able to read them.
func TestConfiguration(t *testing.T) {
	const public = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
	for name, tc := range map[string]struct {
		env  map[string]string
		kind string
		want string
	}{
		"fine":             {kind: Hourly},
		"no bucket":        {env: map[string]string{"BACKUP_S3_BUCKET": ""}, kind: Hourly, want: "BACKUP_S3_BUCKET"},
		"plain http":       {env: map[string]string{"BACKUP_S3_ENDPOINT": "http://storage.test"}, kind: Hourly, want: "https://"},
		"a private key":    {env: map[string]string{"BACKUP_AGE_RECIPIENTS": "AGE-SECRET-KEY-1QQQQ"}, kind: Hourly, want: "holds a private key"},
		"no key":           {env: map[string]string{"BACKUP_AGE_RECIPIENTS": ""}, kind: Hourly, want: "nothing is stored without encryption"},
		"a wrong key":      {env: map[string]string{"BACKUP_AGE_RECIPIENTS": "age1x"}, kind: Hourly, want: "BACKUP_AGE_RECIPIENTS"},
		"no directories":   {kind: Daily, want: "BACKUP_DOCUMENTS_DIR"},
		"an unknown kind":  {kind: "weekly", want: "hourly or daily"},
		"with directories": {env: map[string]string{"BACKUP_DOCUMENTS_DIR": "/a", "BACKUP_BOARD_PACKS_DIR": "/b"}, kind: Daily},
	} {
		t.Run(name, func(t *testing.T) {
			for key, value := range map[string]string{"BACKUP_S3_BUCKET": "b", "BACKUP_S3_ENDPOINT": "https://storage.test", "BACKUP_AGE_RECIPIENTS": public, "BACKUP_DOCUMENTS_DIR": "", "BACKUP_BOARD_PACKS_DIR": "", "BACKUP_S3_PLAIN_HTTP": ""} {
				if other, given := tc.env[key]; given {
					value = other
				}
				t.Setenv(key, value)
			}
			c, err := FromEnv()
			if err == nil {
				err = c.complete(tc.kind)
			}
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET-KEY-1Q") {
				t.Error("the error shows the private key")
			}
		})
	}
}
