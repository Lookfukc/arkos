package arkos_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	arkos "github.com/Lookfukc/arkos/sdk/go"
)

// newFakeAdmin 建一个密码正确的管理口假服务端，并登记已经存在的存储桶。
func newFakeAdmin(buckets ...string) *fakeAdmin {
	return &fakeAdmin{password: testAdminPassword, buckets: buckets}
}

// wantBucketResult 断言 BucketExists / EnsureBucket 的返回值：wantErr 为 true 时只要求返回了错误。
func wantBucketResult(t *testing.T, got, want bool, err error, wantErr bool) {
	t.Helper()
	if (err != nil) != wantErr {
		t.Fatalf("error = %v, want error: %v", err, wantErr)
	}
	if err == nil && got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// fakeBuckets 是只认「查存储桶」和「建存储桶」的数据口，存在的存储桶记在 names 里。
type fakeBuckets struct {
	mu        sync.Mutex
	names     map[string]bool
	puts      []recorded // 建存储桶的请求，线路上的原样
	headHits  int
	putStatus int // 非 0 时建存储桶一律回这个状态码
}

func newFakeBuckets(names ...string) *fakeBuckets {
	f := &fakeBuckets{names: map[string]bool{}}
	for _, n := range names {
		f.names[n] = true
	}
	return f
}

func (f *fakeBuckets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	name := strings.TrimPrefix(r.URL.Path, "/")
	switch r.Method {
	case http.MethodHead:
		f.headHits++
		if f.names[name] {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	case http.MethodPut:
		f.puts = append(f.puts, recorded{method: r.Method, host: r.Host, uri: r.RequestURI, header: r.Header.Clone(), body: body})
		if f.putStatus != 0 {
			w.WriteHeader(f.putStatus)
			return
		}
		if f.names[name] {
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.names[name] = true
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func newDataPortClient(t *testing.T, f *fakeBuckets) *arkos.Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := arkos.New(srv.URL, testAK, testSK, arkos.Options{Region: testRegion})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestBucketExistsOnAdminPort(t *testing.T) {
	c, _ := newAdminClient(t, newFakeAdmin("photos"))

	exists, err := c.BucketExists(context.Background(), "photos")
	wantBucketResult(t, exists, true, err, false)

	exists, err = c.BucketExists(context.Background(), "videos")
	wantBucketResult(t, exists, false, err, false)
}

func TestEnsureBucketCreatesThenDoesNothing(t *testing.T) {
	f := newFakeAdmin()
	c, _ := newAdminClient(t, f)

	created, err := c.EnsureBucket(context.Background(), "photos")
	wantBucketResult(t, created, true, err, false)

	created, err = c.EnsureBucket(context.Background(), "photos")
	wantBucketResult(t, created, false, err, false)

	if len(f.bucketBodies) != 1 {
		t.Fatalf("create bucket was called %d times, want 1", len(f.bucketBodies))
	}
	if got := f.bucketBodies[0]; got != `{"name":"photos","publicRead":false,"quotaBytes":0}` {
		t.Fatalf("create bucket body = %s", got)
	}
}

func TestEnsureBucketPublicRead(t *testing.T) {
	f := newFakeAdmin()
	c, _ := newAdminClient(t, f)

	created, err := c.EnsureBucket(context.Background(), "static-site", arkos.EnsureBucketOptions{PublicRead: true})
	wantBucketResult(t, created, true, err, false)

	if len(f.bucketBodies) != 1 || !strings.Contains(f.bucketBodies[0], `"publicRead":true`) {
		t.Fatalf("create bucket bodies = %v", f.bucketBodies)
	}
}

func TestEnsureBucketKeepsExistingBucket(t *testing.T) {
	f := newFakeAdmin("photos")
	c, _ := newAdminClient(t, f)

	created, err := c.EnsureBucket(context.Background(), "photos", arkos.EnsureBucketOptions{PublicRead: true})
	wantBucketResult(t, created, false, err, false)

	if len(f.bucketBodies) != 0 {
		t.Fatalf("an existing bucket must not be created again, got %v", f.bucketBodies)
	}
}

func TestEnsureBucketWhenAnotherProcessCreatedItFirst(t *testing.T) {
	f := newFakeAdmin()
	f.raceOnCreate = true
	c, _ := newAdminClient(t, f)

	created, err := c.EnsureBucket(context.Background(), "photos")
	wantBucketResult(t, created, false, err, false)

	if len(f.bucketBodies) != 1 {
		t.Fatalf("create bucket was called %d times, want 1", len(f.bucketBodies))
	}
}

func TestEnsureBucketStopsWhenLookupFails(t *testing.T) {
	f := newFakeAdmin()
	f.lookupStatus = http.StatusForbidden
	c, _ := newAdminClient(t, f)

	_, err := c.EnsureBucket(context.Background(), "photos")
	var ae *arkos.AdminError
	if !errors.As(err, &ae) || ae.Status != http.StatusForbidden {
		t.Fatalf("error = %v, want *arkos.AdminError with status 403", err)
	}
	if len(f.bucketBodies) != 0 {
		t.Fatalf("bucket must not be created when the lookup fails, got %v", f.bucketBodies)
	}
}

func TestEnsureBucketReportsCreateFailure(t *testing.T) {
	f := newFakeAdmin()
	f.createStatus = http.StatusInternalServerError
	c, _ := newAdminClient(t, f)

	_, err := c.EnsureBucket(context.Background(), "photos")
	var ae *arkos.AdminError
	if !errors.As(err, &ae) || ae.Status != http.StatusInternalServerError {
		t.Fatalf("error = %v, want *arkos.AdminError with status 500", err)
	}
}

func TestCreateBucketWithKeyStillFailsOnExistingBucket(t *testing.T) {
	f := newFakeAdmin("photos")
	c, _ := newAdminClient(t, f)

	_, err := c.CreateBucketWithKey(context.Background(), "photos", "", "readwrite", false, 0, 0)
	var ae *arkos.AdminError
	if !errors.As(err, &ae) || ae.Status != http.StatusConflict {
		t.Fatalf("error = %v, want *arkos.AdminError with status 409", err)
	}
	logins, _, keyCalls := f.counts()
	if keyCalls != 0 || logins != 1 {
		t.Fatalf("key calls = %d, logins = %d; want 0 and 1", keyCalls, logins)
	}
}

func TestBucketExistsOnDataPort(t *testing.T) {
	c := newDataPortClient(t, newFakeBuckets("photos"))

	exists, err := c.BucketExists(context.Background(), "photos")
	wantBucketResult(t, exists, true, err, false)

	exists, err = c.BucketExists(context.Background(), "videos")
	wantBucketResult(t, exists, false, err, false)
}

func TestEnsureBucketOnDataPortCreatesOnce(t *testing.T) {
	f := newFakeBuckets()
	c := newDataPortClient(t, f)

	created, err := c.EnsureBucket(context.Background(), "photos")
	wantBucketResult(t, created, true, err, false)

	created, err = c.EnsureBucket(context.Background(), "photos")
	wantBucketResult(t, created, false, err, false)

	if len(f.puts) != 1 || f.puts[0].uri != "/photos" {
		t.Fatalf("put requests = %+v", f.puts)
	}
	if auth := f.puts[0].header.Get("Authorization"); !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+testAK+"/") {
		t.Fatalf("put is not signed with the access key: %q", auth)
	}
}

func TestEnsureBucketOnDataPortNeedsAdminForPublicRead(t *testing.T) {
	f := newFakeBuckets()
	c := newDataPortClient(t, f)

	_, err := c.EnsureBucket(context.Background(), "photos", arkos.EnsureBucketOptions{PublicRead: true})
	if !errors.Is(err, arkos.ErrPublicBucketNeedsAdmin) {
		t.Fatalf("error = %v, want arkos.ErrPublicBucketNeedsAdmin", err)
	}
	if len(f.puts) != 0 {
		t.Fatalf("bucket must not be created, got %+v", f.puts)
	}
}

func TestEnsureBucketOnDataPortWhenAnotherProcessCreatedItFirst(t *testing.T) {
	f := newFakeBuckets()
	f.putStatus = http.StatusConflict
	c := newDataPortClient(t, f)

	created, err := c.EnsureBucket(context.Background(), "photos")
	wantBucketResult(t, created, false, err, false)

	if len(f.puts) != 1 {
		t.Fatalf("create bucket was called %d times, want 1", len(f.puts))
	}
}

func TestEnsureBucketOnDataPortReportsFailure(t *testing.T) {
	f := newFakeBuckets()
	f.putStatus = http.StatusForbidden
	c := newDataPortClient(t, f)

	_, err := c.EnsureBucket(context.Background(), "photos")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("error = %v, want one that mentions 403", err)
	}
}
