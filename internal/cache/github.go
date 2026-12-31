package cache

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

// ServeGuest speaks both versions of GitHub's cache protocol.
func (c *Cache) ServeGuest(w http.ResponseWriter, r *http.Request, instance string) {
	kind, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/guest/v1/cache/"), "/")
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	j := client{vm: c.vm(instance), kind: api.CacheKind(kind), token: api.Secret(token), strict: api.StrictCacheClient(r.UserAgent())}
	method, is2 := strings.CutPrefix(path, "twirp/github.actions.results.api.v1.CacheService/")
	path, is1 := strings.CutPrefix(path, "_apis/artifactcache/")
	if j.kind != api.CacheActions && j.kind != api.CacheVolume || !is1 && !is2 {
		httpjson.WriteError(c.o.Log, w, r, httpjson.Errorf(api.CodeNotFound, "there is no such cache service"))
		return
	}
	j.vm.within(w, r, func(r *http.Request) {
		if is2 {
			c.version2(w, r, j, method)
		} else {
			c.version1(w, r, j, path)
		}
	})
}

const (
	protobuf         = "application/protobuf"
	lookupOnlyHeader = "X-Runherd-Lookup-Only"
)

// question has the fields of all requests of version 2.
type question struct {
	key, version string
	restoreKeys  []string
	size         int64
}

// keys lists the key and what may stand in for it. BuildKit repeats the first.
func (q question) keys() []string { return slices.Compact(append([]string{q.key}, q.restoreKeys...)) }

// answer has the fields of all answers of version 2.
type answer struct {
	OK          bool    `json:"ok"`
	UploadURL   string  `json:"signed_upload_url,omitempty"`
	DownloadURL string  `json:"signed_download_url,omitempty"`
	MatchedKey  string  `json:"matched_key,omitempty"`
	Scope       *string `json:"scope,omitempty"`
	EntryID     int64   `json:"entry_id,omitempty,string"`
	Message     string  `json:"message,omitempty"`
}

// version2 answers GitHub's current protocol: Twirp, with JSON from GitHub's
// toolkit and BuildKit and with protobuf from sccache. Clients repeat a call after
// a status of 500 and above, so there is none.
func (c *Cache) version2(w http.ResponseWriter, r *http.Request, j client, method string) {
	binary := strings.HasPrefix(r.Header.Get("Content-Type"), protobuf)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMessage))
	var q question
	switch {
	case err != nil:
	case binary:
		q, err = parseProtobuf(method, body)
	default:
		q, err = parseJSON(body)
	}
	if err != nil {
		twirpError(w, http.StatusBadRequest, "malformed", err.Error())
		return
	}
	var a answer
	switch method {
	case "CheckVolumeAccess":
		if j.kind != api.CacheVolume {
			twirpError(w, http.StatusNotFound, "bad_route", "there is no method "+method)
			return
		}
		err := c.verifyVolume(r.Context(), j)
		switch {
		case err == nil:
			a = answer{OK: true}
		case httpjson.IsCode(err, api.CodeForbidden):
			twirpError(w, http.StatusForbidden, "permission_denied", reason(err))
			return
		case httpjson.IsCode(err, api.CodeBadRequest), httpjson.IsCode(err, api.CodeNotFound), httpjson.IsCode(err, api.CodeUnsupported):
			twirpError(w, http.StatusNotFound, "unimplemented", reason(err))
			return
		default:
			a.Message = reason(err)
		}
	case "GetCacheEntryDownloadURL":
		if r.Header.Get(lookupOnlyHeader) == "1" {
			if e := c.lookupOnly(r.Context(), j, q.keys(), q.version); e != nil {
				scope := e.Scope
				a = answer{OK: true, MatchedKey: e.Key, Scope: &scope}
			}
		} else if h := c.lookup(r.Context(), j, q.keys(), q.version); h != nil {
			a = answer{OK: true, MatchedKey: h.entry.Key, DownloadURL: c.address(r.Host, grant{VM: j.vm.id, Digest: h.entry.Digest})}
		}
	case "CreateCacheEntry":
		u, err := c.reserve(r.Context(), j, q.key, q.version, 0)
		switch {
		case err == nil:
			a = answer{OK: true, UploadURL: c.address(r.Host, grant{VM: j.vm.id, Upload: strconv.Itoa(u.number), Strict: j.strict})}
		case httpjson.IsCode(err, api.CodeConflict):
			// To clients this code means that there is nothing left to do.
			twirpError(w, http.StatusConflict, "already_exists", reason(err))
			return
		case httpjson.IsCode(err, api.CodeForbidden):
			// The toolkit knows this beginning and warns only once.
			a.Message = "cache write denied: " + reason(err)
		default:
			a.Message = reason(err)
		}
	case "FinalizeCacheEntryUpload":
		if a.EntryID, err = c.finishByKey(r.Context(), j.find(q.key, q.version), q.size); err != nil {
			a.Message = reason(err)
		}
		a.OK = err == nil
	default:
		twirpError(w, http.StatusNotFound, "bad_route", "there is no method "+method)
		return
	}
	if binary {
		w.Header().Set("Content-Type", protobuf)
		_, _ = w.Write(a.protobuf())
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func twirpError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "msg": message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// parseJSON accepts both spellings of protobuf's JSON, and numbers as strings.
func parseJSON(b []byte) (question, error) {
	var in struct {
		Key          string      `json:"key"`
		Version      string      `json:"version"`
		RestoreKeys  []string    `json:"restore_keys"`
		RestoreKeys2 []string    `json:"restoreKeys"`
		Size         json.Number `json:"size_bytes"`
		Size2        json.Number `json:"sizeBytes"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return question{}, err
	}
	size, err := strconv.ParseInt(cmp.Or(string(in.Size), string(in.Size2), "0"), 10, 64)
	if err == nil && size < 0 {
		return question{}, fmt.Errorf("size_bytes must not be negative")
	}
	return question{key: in.Key, version: in.Version, restoreKeys: append(in.RestoreKeys, in.RestoreKeys2...), size: size}, err
}

// parseProtobuf reads the same from GitHub's results/api/v1/cache.proto.
func parseProtobuf(method string, b []byte) (q question, err error) {
	for len(b) > 0 {
		field, kind, n := protowire.ConsumeTag(b)
		if n < 0 {
			return q, protowire.ParseError(n)
		}
		b = b[n:]
		if n = protowire.ConsumeFieldValue(field, kind, b); n < 0 {
			return q, protowire.ParseError(n)
		}
		switch {
		case kind == protowire.VarintType && field == 3:
			size, _ := protowire.ConsumeVarint(b)
			if size > math.MaxInt64 {
				return q, fmt.Errorf("size_bytes overflows int64")
			}
			q.size = int64(size)
		case kind == protowire.BytesType:
			text, _ := protowire.ConsumeString(b)
			switch {
			case field == 2:
				q.key = text
			case field == 4 || field == 3 && method == "CreateCacheEntry":
				q.version = text
			case field == 3:
				q.restoreKeys = append(q.restoreKeys, text)
			}
		}
		b = b[n:]
	}
	return q, nil
}

func (a answer) protobuf() []byte {
	b := protowire.AppendTag(nil, 1, protowire.VarintType)
	b = protowire.AppendVarint(b, protowire.EncodeBool(a.OK))
	if a.EntryID != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(a.EntryID))
	}
	for i, text := range []string{a.UploadURL + a.DownloadURL, a.MatchedKey + a.Message} {
		if text != "" {
			b = protowire.AppendTag(b, protowire.Number(2+i), protowire.BytesType)
			b = protowire.AppendString(b, text)
		}
	}
	return b
}

// version1 answers the protocol of GitHub Enterprise Server.
func (c *Cache) version1(w http.ResponseWriter, r *http.Request, j client, path string) {
	name, isUpload := strings.CutPrefix(path, "caches/")
	switch {
	case r.Method == http.MethodGet && path == "cache":
		query := r.URL.Query()
		if r.Header.Get(lookupOnlyHeader) == "1" {
			e := c.lookupOnly(r.Context(), j, strings.Split(query.Get("keys"), ","), query.Get("version"))
			if e == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{
				"cacheKey":     e.Key,
				"cacheVersion": e.Version,
				"scope":        e.Scope,
				"creationTime": e.CreatedAt.UTC().Format(time.RFC3339),
			})
			return
		}
		h := c.lookup(r.Context(), j, strings.Split(query.Get("keys"), ","), query.Get("version"))
		if h == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"cacheKey":        h.entry.Key,
			"cacheVersion":    h.entry.Version,
			"scope":           h.entry.Scope,
			"creationTime":    h.entry.CreatedAt.UTC().Format(time.RFC3339),
			"archiveLocation": c.address(r.Host, grant{VM: j.vm.id, Digest: h.entry.Digest}),
		})
	case r.Method == http.MethodGet && path == "caches":
		// The toolkit lists similar keys after a miss, but only to log them.
		writeJSON(w, http.StatusOK, map[string]any{"totalCount": 0, "artifactCaches": []string{}})
	case r.Method == http.MethodPost && path == "caches":
		var in struct {
			Key     string `json:"key"`
			Version string `json:"version"`
			Size    int64  `json:"cacheSize"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxMessage)
		err := httpjson.Read(r, &in)
		var u *upload
		if err == nil && in.Size < 0 {
			err = httpjson.Errorf(api.CodeBadRequest, "cacheSize must not be negative")
		}
		if err == nil {
			u, err = c.reserve(r.Context(), j, in.Key, in.Version, in.Size)
		}
		if err != nil {
			version1Error(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]int{"cacheId": u.number})
	case r.Method == http.MethodPatch && isUpload:
		u, body := j.upload(name), newIncoming(w, r)
		err := c.take(u, body, func() error {
			var from, to int64
			if n, _ := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/", &from, &to); n < 2 || from < 0 || to < from || to > maxBlock {
				return httpjson.Errorf(api.CodeBadRequest, "a chunk needs a Content-Range")
			}
			return u.put(r.Context(), c.o.Blobs, fmt.Sprint(from, "-", to), from, to-from+1, body)
		})
		if err != nil {
			version1Error(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && isUpload:
		var in struct {
			Size int64 `json:"size"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxMessage)
		err := httpjson.Read(r, &in)
		if err == nil {
			u := j.upload(name)
			u.inSequence()
			_, err = c.finish(r.Context(), u, in.Size)
		}
		if err != nil {
			version1Error(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		version1Error(w, httpjson.Errorf(api.CodeNotFound, "there is no such call"))
	}
}

// version1Error answers a failure. The toolkit shows the message of a 400 to the
// user and takes everything else for an entry that another job is saving.
func version1Error(w http.ResponseWriter, err error) {
	status, key := http.StatusBadRequest, ""
	if httpjson.IsCode(err, api.CodeConflict) {
		status, key = http.StatusConflict, "ArtifactCacheItemAlreadyExistsException"
	}
	writeJSON(w, status, map[string]string{"message": reason(err), "typeKey": key})
}
