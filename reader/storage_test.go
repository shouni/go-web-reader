package reader

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/shouni/go-remote-io/remoteio"
)

var (
	_ remoteio.Reader  = (*stubReader)(nil)
	_ io.Closer        = (*stubCloser)(nil)
	_ remoteio.Factory = (*stubFactory)(nil)
)

// stubReader is a store with only Open swapped in.
//
// It embeds remoteio.Store because Open is the only method reader uses. Calling any other method
// crashes on nil, which also states that operations other than reading are not this package's
// responsibility. Falling behind at build time is caught by the assertion against remoteio.Reader,
// the seam actually used.
type stubReader struct {
	remoteio.Store

	content  string
	err      error
	lastPath string
}

func (s *stubReader) Open(_ context.Context, path string) (io.ReadCloser, error) {
	s.lastPath = path
	if s.err != nil {
		return nil, s.err
	}
	return io.NopCloser(strings.NewReader(s.content)), nil
}

type stubCloser struct {
	closed int
	err    error
}

func (s *stubCloser) Close() error {
	s.closed++
	return s.err
}

// A stub that satisfies remoteio.Factory.
type stubFactory struct {
	reader     remoteio.Store // held as the interface, not the concrete type
	readerErr  error
	closeErr   error
	closeCalls int
}

func (s *stubFactory) Store() (remoteio.Store, error) {
	if s.readerErr != nil {
		return nil, s.readerErr
	}
	// If this is nil, the caller correctly detects it as store == nil.
	return s.reader, nil
}

// Handler is not used by reader. It exists only to satisfy remoteio.Factory.
func (s *stubFactory) Handler() (remoteio.Handler, error) { return nil, nil }

func (s *stubFactory) Close() error {
	s.closeCalls++
	return s.closeErr
}

// storageCache takes the cache for a scheme out for a test.
func storageCache(t *testing.T, r *UniversalReader, scheme string) *storageReaderCache {
	t.Helper()

	cache, ok := r.storages[scheme]
	if !ok {
		t.Fatalf("no storage registered for scheme %q", scheme)
	}
	return cache
}

func TestOpenGCSUsesInjectedReader(t *testing.T) {
	t.Parallel()

	storageReader := &stubReader{content: "gcs body"}
	r := newTestReader(t, &stubExtractor{})
	storageCache(t, r, remoteio.SchemeGCS).reader = storageReader

	stream, err := r.Open(context.Background(), "gs://bucket/path.txt")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer stream.Close()

	body, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if got := string(body); got != "gcs body" {
		t.Fatalf("body = %q, want %q", got, "gcs body")
	}
	if storageReader.lastPath != "gs://bucket/path.txt" {
		t.Fatalf("reader.lastPath = %q", storageReader.lastPath)
	}
}

func TestOpenStorageReusesCachedReader(t *testing.T) {
	t.Parallel()

	var factoryCalls int
	r := newTestReader(t, &stubExtractor{},
		WithGCSFactory(func(context.Context) (remoteio.Factory, error) {
			factoryCalls++
			return &stubFactory{reader: &stubReader{content: "gcs body"}}, nil
		}),
	)
	defer func() { _ = r.Close() }()

	for i := range 3 {
		stream, err := r.Open(context.Background(), "gs://bucket/path.txt")
		if err != nil {
			t.Fatalf("Open() #%d error = %v", i, err)
		}
		if err := stream.Close(); err != nil {
			t.Fatalf("stream.Close() error = %v", err)
		}
	}

	if factoryCalls != 1 {
		t.Fatalf("factoryCalls = %d, want 1", factoryCalls)
	}
}

func TestNewStorageReaderClosesFactoryOnReaderError(t *testing.T) {
	t.Parallel()

	factory := &stubFactory{
		readerErr: errors.New("reader failed"),
	}

	_, _, err := newStorageReader(context.Background(), func(context.Context) (remoteio.Factory, error) {
		return factory, nil
	})
	if err == nil {
		t.Fatal("newStorageReader() error = nil, want error")
	}
	if factory.closeCalls != 1 {
		t.Fatalf("factory.closeCalls = %d, want 1", factory.closeCalls)
	}
}

func TestNewStorageReaderClosesFactoryOnNilReader(t *testing.T) {
	t.Parallel()

	// The reader field is left at its initial value (nil).
	// This simulates Store() returning (remoteio.Store)(nil).
	factory := &stubFactory{}

	_, _, err := newStorageReader(context.Background(), func(context.Context) (remoteio.Factory, error) {
		return factory, nil
	})
	if err == nil {
		t.Fatal("newStorageReader() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "store is nil") {
		t.Fatalf("unexpected error message: %v", err)
	}
	if factory.closeCalls != 1 {
		t.Fatalf("factory.closeCalls = %d, want 1", factory.closeCalls)
	}
}

func TestCloseClosesManagedResources(t *testing.T) {
	t.Parallel()

	gcsCloser := &stubCloser{}
	r := newTestReader(t, &stubExtractor{})
	gcsCache := storageCache(t, r, remoteio.SchemeGCS)
	gcsCache.reader = &stubReader{}
	gcsCache.closer = gcsCloser

	if err := r.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if gcsCloser.closed != 1 {
		t.Fatalf("close count = %d, want 1", gcsCloser.closed)
	}
	if gcsCache.reader != nil || gcsCache.closer != nil {
		t.Fatal("managed resources were not cleared")
	}
}

// Close must be terminal, and Open after release must return ErrClosed.
func TestOpenAfterCloseIsRejected(t *testing.T) {
	t.Parallel()

	r := newTestReader(t, &stubExtractor{})
	storageCache(t, r, remoteio.SchemeGCS).reader = &stubReader{content: "x"}

	if err := r.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	_, err := r.Open(context.Background(), "gs://bucket/path.txt")
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("Open() after Close error = %v, want ErrClosed", err)
	}
}

// Open after Close must not call the factory again (no new GCS client is created).
func TestOpenAfterCloseDoesNotReinitialize(t *testing.T) {
	t.Parallel()

	var factories []*stubFactory
	r := newTestReader(t, &stubExtractor{},
		WithGCSFactory(func(context.Context) (remoteio.Factory, error) {
			f := &stubFactory{reader: &stubReader{content: "gcs body"}}
			factories = append(factories, f)
			return f, nil
		}),
	)

	stream, err := r.Open(context.Background(), "gs://bucket/path.txt")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("stream.Close() error = %v", err)
	}

	if err := r.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if _, err := r.Open(context.Background(), "gs://bucket/path.txt"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Open() after Close error = %v, want ErrClosed", err)
	}

	if len(factories) != 1 {
		t.Fatalf("factory count = %d, want 1 (must not be recreated after Close)", len(factories))
	}
	if factories[0].closeCalls != 1 {
		t.Fatalf("factories[0].closeCalls = %d, want 1", factories[0].closeCalls)
	}

	// Close must be idempotent (closing twice is not an error).
	if err := r.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if factories[0].closeCalls != 1 {
		t.Fatalf("closeCalls after second Close = %d, want 1", factories[0].closeCalls)
	}
}

// gs:// must open with the default URL safety check in place.
//
// securenet.ValidateURL (netarmor v1.3.0 and later) rejects anything other than http/https, so
// running every scheme through the check would make GCS impossible to open. This is the only test
// that checks it without swapping the default validator, so it does not pass WithSafeURLValidator.
func TestOpenStorageWithDefaultURLValidator(t *testing.T) {
	t.Parallel()

	const uri = "gs://bucket/path.txt"
	r := New(WithExtractor(&stubExtractor{}), WithGCSFactory(func(context.Context) (remoteio.Factory, error) {
		return &stubFactory{reader: &stubReader{content: "storage body"}}, nil
	}))
	defer func() { _ = r.Close() }()

	stream, err := r.Open(context.Background(), uri)
	if err != nil {
		t.Fatalf("Open(%s) error = %v", uri, err)
	}
	defer func() { _ = stream.Close() }()

	body, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if got := string(body); got != "storage body" {
		t.Fatalf("body = %q, want %q", got, "storage body")
	}
}
