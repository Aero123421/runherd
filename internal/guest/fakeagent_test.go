package guest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	vmToken  = "token-of-the-vm"
	jobToken = "token-of-the-job"
)

// fakeAgent has an agent's cache: both versions of GitHub's service with blobs as
// in Azure, once for actions and once for volumes.
type fakeAgent struct {
	*httptest.Server
	t      *testing.T
	mux    *http.ServeMux
	attach func(image []byte) (serial string)

	mu      sync.Mutex
	entries map[string]*entry // by kind, version and key
	blobs   []*entry
	calls   []string // what was called, for tests that have to know
}

type entry struct {
	key    string
	data   []byte
	blocks map[string][]byte
	done   bool
}

func newFakeAgent(t *testing.T) *fakeAgent {
	mux := http.NewServeMux()
	a := &fakeAgent{t: t, mux: mux, entries: map[string]*entry{}}
	for _, kind := range []string{"actions", "volume"} {
		mux.HandleFunc("POST /guest/v1/cache/"+kind+cacheV2+"{method}", func(w http.ResponseWriter, r *http.Request) { a.v2(kind, w, r) })
	}
	const v1 = "/guest/v1/cache/actions" + cacheV1
	mux.HandleFunc("GET "+v1+"cache", a.v1Lookup)
	mux.HandleFunc("POST "+v1+"caches", a.v1Reserve)
	mux.HandleFunc("PATCH "+v1+"caches/{id}", a.v1Upload)
	mux.HandleFunc("POST "+v1+"caches/{id}", func(w http.ResponseWriter, r *http.Request) { a.blob(r).done = true })
	mux.HandleFunc("PUT /blobs/{id}", a.put)
	mux.HandleFunc("GET /blobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.blob(r).data))
	})
	mux.HandleFunc("POST /guest/v1/attach", a.attachVolume)
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.calls = append(a.calls, r.Method+" "+r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "/guest/v1/cache/") &&
			(r.Header.Get("X-Runherd-Token") != vmToken || r.Header.Get("Authorization") != "Bearer "+jobToken) {
			t.Errorf("%s came without both tokens: %v", r.URL.Path, r.Header)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *fakeAgent) find(kind, version string, keys ...string) *entry {
	if len(keys) > 0 {
		if e := a.entries[kind+version+keys[0]]; e != nil && e.done {
			return e
		}
	}
	for _, k := range keys {
		for id, e := range a.entries {
			if e.done && strings.HasPrefix(id, kind+version+k) {
				return e
			}
		}
	}
	return nil
}

// reserve returns the address of a new entry, or "" if there is one already.
func (a *fakeAgent) reserve(r *http.Request, kind, version, key string) string {
	id := kind + version + key
	if a.entries[id] != nil {
		return ""
	}
	e := &entry{key: key, blocks: map[string][]byte{}}
	a.entries[id] = e
	return a.address(r, e)
}

func (a *fakeAgent) address(r *http.Request, e *entry) string {
	a.blobs = append(a.blobs, e)
	return fmt.Sprintf("http://%s/blobs/%d?sig=x%%2Fy", r.Host, len(a.blobs))
}

func (a *fakeAgent) blob(r *http.Request) *entry {
	n, _ := strconv.Atoi(r.PathValue("id")) // from 1, because GitHub's client takes 0 for no ID
	return a.blobs[n-1]
}

func (a *fakeAgent) v2(kind string, w http.ResponseWriter, r *http.Request) {
	var q struct {
		Key         string   `json:"key"`
		Version     string   `json:"version"`
		RestoreKeys []string `json:"restore_keys"`
		SizeBytes   int64    `json:"size_bytes,string"`
	}
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		a.t.Error(err)
	}
	answer := map[string]any{"ok": false}
	switch r.PathValue("method") {
	case "CheckVolumeAccess":
		if kind != "volume" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		answer = map[string]any{"ok": true}
	case "GetCacheEntryDownloadURL":
		if e := a.find(kind, q.Version, append([]string{q.Key}, q.RestoreKeys...)...); e != nil {
			answer = map[string]any{"ok": true, "matched_key": e.key, "signed_download_url": a.address(r, e)}
		}
	case "CreateCacheEntry":
		if address := a.reserve(r, kind, q.Version, q.Key); address != "" {
			answer = map[string]any{"ok": true, "signed_upload_url": address}
		} else {
			answer["message"] = "the entry exists"
		}
	case "FinalizeCacheEntryUpload":
		e := a.entries[kind+q.Version+q.Key]
		if int64(len(e.data)) != q.SizeBytes {
			a.t.Errorf("%d bytes were stored, not %d", len(e.data), q.SizeBytes)
		}
		e.done = true
		answer = map[string]any{"ok": true, "entry_id": "1"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

func (a *fakeAgent) put(w http.ResponseWriter, r *http.Request) {
	e, q := a.blob(r), r.URL.Query()
	if q.Get("sig") != "x/y" {
		a.t.Errorf("the signature was damaged: %s", r.URL)
	}
	body, _ := io.ReadAll(r.Body)
	switch q.Get("comp") {
	case "block":
		if id, err := base64.StdEncoding.DecodeString(q.Get("blockid")); err != nil || len(id) != 48 {
			a.t.Errorf("block ID %q: %v", id, err)
		}
		e.blocks[q.Get("blockid")] = body
	case "blocklist":
		var list struct{ Latest []string }
		if err := xml.Unmarshal(body, &list); err != nil {
			a.t.Error(err)
		}
		e.data = nil
		for _, id := range list.Latest {
			e.data = append(e.data, e.blocks[id]...)
		}
	default:
		e.data = body
	}
	w.WriteHeader(http.StatusCreated)
}

func (a *fakeAgent) v1Lookup(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	e := a.find("actions", q.Get("version"), strings.Split(q.Get("keys"), ",")...)
	if e == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"cacheKey": e.key, "archiveLocation": a.address(r, e)})
}

func (a *fakeAgent) v1Reserve(w http.ResponseWriter, r *http.Request) {
	var q struct{ Key, Version string }
	_ = json.NewDecoder(r.Body).Decode(&q)
	if a.reserve(r, "actions", q.Version, q.Key) == "" {
		w.WriteHeader(http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]int{"cacheId": len(a.blobs)})
}

func (a *fakeAgent) v1Upload(w http.ResponseWriter, r *http.Request) {
	var from int
	_, _ = fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-", &from)
	body, _ := io.ReadAll(r.Body)
	e := a.blob(r)
	if len(e.data) < from+len(body) {
		e.data = append(e.data, make([]byte, from+len(body)-len(e.data))...)
	}
	copy(e.data[from:], body)
	w.WriteHeader(http.StatusNoContent)
}

func (a *fakeAgent) attachVolume(w http.ResponseWriter, r *http.Request) {
	var q api.AttachRequest
	_ = json.NewDecoder(r.Body).Decode(&q)
	if q.RuntimeToken != jobToken || r.Header.Get("Authorization") != "Bearer "+vmToken {
		a.t.Error("the request for a volume came without both tokens")
	}
	var answer api.AttachResponse
	if e := a.find("volume", q.Version, append([]string{q.Key}, q.RestoreKeys...)...); e != nil {
		answer = api.AttachResponse{Hit: true, MatchedKey: e.key, Serial: a.attach(e.data), Size: int64(len(e.data))}
	}
	_ = json.NewEncoder(w).Encode(answer)
}
