package store

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeGCS is the subset of the Cloud Storage JSON and XML APIs the adapter
// uses, with the generation preconditions the bucket enforces. It exists so
// the adapter's wiring and error mapping run in credentialless CI; the real
// bucket run (FACTORY_STORE_TEST_BUCKET) is the authority on semantics.
//
// Bucket failBucket answers every request with 400 so infrastructure errors
// can be exercised without the client's retry backoff.
type fakeGCS struct {
	mu      sync.Mutex
	next    int64
	buckets map[string]map[string]fakeObject
}

type fakeObject struct {
	data       []byte
	generation int64
}

const failBucket = "fail"

func newFakeGCS() *fakeGCS {
	return &fakeGCS{next: 1000, buckets: map[string]map[string]fakeObject{}}
}

// serve starts the fake and returns a server the test closes.
func (f *fakeGCS) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	switch {
	case strings.Contains(path, "/b/"+failBucket+"/"), strings.HasPrefix(path, "/"+failBucket+"/"):
		fail(w, http.StatusBadRequest, "fail bucket")
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/upload/storage/v1/b/"):
		f.upload(w, r, strings.TrimPrefix(path, "/upload/storage/v1/b/"))
	case strings.HasPrefix(path, "/storage/v1/b/"):
		f.jsonAPI(w, r, strings.TrimPrefix(path, "/storage/v1/b/"))
	default:
		f.xmlRead(w, strings.TrimPrefix(path, "/"), r.URL.Query().Get("generation"))
	}
}

// generationServed reports whether a read naming a generation may be
// answered with obj: an empty parameter reads the live object; any other
// value must equal the live generation, as the bucket serves no other
// generation to a plain read.
func generationServed(obj fakeObject, generation string) bool {
	if generation == "" {
		return true
	}
	want, err := strconv.ParseInt(generation, 10, 64)
	return err == nil && want == obj.generation
}

// upload handles POST /upload/storage/v1/b/{bucket}/o (multipart).
func (f *fakeGCS) upload(w http.ResponseWriter, r *http.Request, rest string) {
	bucket := strings.TrimSuffix(rest, "/o")
	meta, data, err := parseMultipart(r)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	objects := f.bucket(bucket)
	if !f.preconditionHolds(objects, meta.Name, r.URL.Query().Get("ifGenerationMatch")) {
		fail(w, http.StatusPreconditionFailed, "generation mismatch")
		return
	}
	f.next++
	objects[meta.Name] = fakeObject{data: data, generation: f.next}
	writeJSON(w, objectJSON(bucket, meta.Name, objects[meta.Name]))
}

// jsonAPI handles GET (attrs, alt=media, list) and DELETE under
// /storage/v1/b/{bucket}/o[/{name}].
func (f *fakeGCS) jsonAPI(w http.ResponseWriter, r *http.Request, rest string) {
	bucket, name, _ := strings.Cut(rest, "/o/")
	bucket = strings.TrimSuffix(bucket, "/o")
	objects := f.bucket(bucket)
	obj, exists := objects[name]
	switch {
	case r.Method == http.MethodGet && name == "":
		f.list(w, bucket, objects, r.URL.Query().Get("prefix"))
	case !exists, r.Method == http.MethodGet && !generationServed(obj, r.URL.Query().Get("generation")):
		fail(w, http.StatusNotFound, "no such object")
	case r.Method == http.MethodDelete && !f.preconditionHolds(objects, name, r.URL.Query().Get("ifGenerationMatch")):
		fail(w, http.StatusPreconditionFailed, "generation mismatch")
	case r.Method == http.MethodDelete:
		delete(objects, name)
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Query().Get("alt") == "media":
		writeMedia(w, obj)
	default:
		writeJSON(w, objectJSON(bucket, name, obj))
	}
}

// xmlRead handles GET /{bucket}/{name}[?generation=N], the XML read path.
func (f *fakeGCS) xmlRead(w http.ResponseWriter, rest, generation string) {
	bucket, name, _ := strings.Cut(rest, "/")
	obj, exists := f.bucket(bucket)[name]
	if !exists || !generationServed(obj, generation) {
		fail(w, http.StatusNotFound, "no such object")
		return
	}
	writeMedia(w, obj)
}

func (f *fakeGCS) list(w http.ResponseWriter, bucket string, objects map[string]fakeObject, prefix string) {
	names := []string{}
	for name := range objects {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	items := []map[string]any{}
	for _, name := range names {
		items = append(items, objectJSON(bucket, name, objects[name]))
	}
	writeJSON(w, map[string]any{"kind": "storage#objects", "items": items})
}

func (f *fakeGCS) bucket(name string) map[string]fakeObject {
	if f.buckets[name] == nil {
		f.buckets[name] = map[string]fakeObject{}
	}
	return f.buckets[name]
}

// preconditionHolds applies ifGenerationMatch: absent means no condition,
// 0 means the object must not exist, otherwise the generation must match.
func (f *fakeGCS) preconditionHolds(objects map[string]fakeObject, name, ifGenerationMatch string) bool {
	if ifGenerationMatch == "" {
		return true
	}
	want, _ := strconv.ParseInt(ifGenerationMatch, 10, 64)
	return objects[name].generation == want
}

func parseMultipart(r *http.Request) (*struct{ Name string }, []byte, error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return nil, nil, err
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	metaPart, err := mr.NextPart()
	if err != nil {
		return nil, nil, err
	}
	meta := &struct{ Name string }{}
	if err := json.NewDecoder(metaPart).Decode(meta); err != nil {
		return nil, nil, err
	}
	dataPart, err := mr.NextPart()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(dataPart)
	return meta, data, err
}

func objectJSON(bucket, name string, obj fakeObject) map[string]any {
	return map[string]any{
		"kind":           "storage#object",
		"bucket":         bucket,
		"name":           name,
		"generation":     strconv.FormatInt(obj.generation, 10),
		"metageneration": "1",
		"size":           strconv.Itoa(len(obj.data)),
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeMedia(w http.ResponseWriter, obj fakeObject) {
	w.Header().Set("X-Goog-Generation", strconv.FormatInt(obj.generation, 10))
	w.Header().Set("X-Goog-Metageneration", "1")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	_, _ = w.Write(obj.data)
}

func fail(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":{"code":%d,"message":%q}}`, code, message)
}
