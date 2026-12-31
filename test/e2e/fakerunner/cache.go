package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	version = "0123abcd" // GitHub's client puts a hash of the paths here
	part    = 1 << 20
	v1      = "_apis/artifactcache/"
	v2      = "twirp/github.actions.results.api.v1.CacheService/"
)

// node does what GitHub's actions/cache does, with one file: "restore FILE KEY..." or
// "save FILE KEY". It speaks version 2 of the protocol, and version 1 when CACHE_V1 is
// set. Whatever goes wrong is a line in the log and does not fail the step.
func node(do, file string, keys ...string) {
	c := client{old: os.Getenv("CACHE_V1") != ""}
	var key string
	var err error
	if do == "save" {
		key, err = keys[0], c.save(file, keys[0])
	} else {
		key, err = c.restore(file, keys)
	}
	switch {
	case err != nil:
		fmt.Printf("could not %s %s: %v\n", do, keys[0], err)
	case key == "":
		fmt.Println("nothing found for", keys[0])
	default:
		fmt.Printf("%sd %s\n", do, key)
	}
}

type client struct{ old bool }

// answer has the fields of all answers in both versions.
type answer struct {
	OK          bool   `json:"ok"`
	Message     string `json:"message"`
	UploadURL   string `json:"signed_upload_url"`
	DownloadURL string `json:"signed_download_url"`
	MatchedKey  string `json:"matched_key"`
	CacheID     int    `json:"cacheId"`
	CacheKey    string `json:"cacheKey"`
	Location    string `json:"archiveLocation"`
}

func (c client) restore(file string, keys []string) (string, error) {
	var a answer
	var err error
	if c.old {
		a, err = c.call(http.MethodGet, v1+"cache?keys="+url.QueryEscape(strings.Join(keys, ","))+"&version="+version, nil)
	} else {
		a, err = c.call(http.MethodPost, v2+"GetCacheEntryDownloadURL", map[string]any{"key": keys[0], "restore_keys": keys[1:], "version": version})
	}
	address := a.DownloadURL + a.Location
	if err != nil || address == "" {
		return "", err
	}
	if os.Getenv("CACHE_RANGE") != "" {
		if err := restoreRanges(file, address); err != nil {
			return "", err
		}
		return a.MatchedKey + a.CacheKey, nil
	}
	resp, err := http.Get(address)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the download was answered with %s", resp.Status)
	}
	f, err := os.Create(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.CopyN(f, resp.Body, min(resp.ContentLength, part/4)); err != nil {
		return "", err
	}
	pause()
	_, err = io.Copy(f, resp.Body)
	return a.MatchedKey + a.CacheKey, err
}

// restoreRanges downloads address with parallel HTTP Range 206 requests,
// interrupts two chunks mid-body and resumes them with If-Range, assembles the
// file at exact offsets, and checks its SHA-256 digest against ETag.
func restoreRanges(file, address string) error {
	hc := &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8}}
	defer hc.CloseIdleConnections()

	headReq, err := http.NewRequest(http.MethodHead, address, nil)
	if err != nil {
		return err
	}
	headResp, err := hc.Do(headReq)
	if err != nil {
		return err
	}
	headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		return fmt.Errorf("HEAD answered %s", headResp.Status)
	}
	if got := headResp.Header.Get("Accept-Ranges"); got != "bytes" {
		return fmt.Errorf("Accept-Ranges = %q, want bytes", got)
	}
	total := headResp.ContentLength
	if total <= 0 {
		return fmt.Errorf("HEAD Content-Length = %d", total)
	}
	etag := headResp.Header.Get("ETag")
	if etag == "" {
		return errors.New("HEAD response missing ETag")
	}

	type span struct{ start, end int64 }
	var chunks []span
	for off := int64(0); off < total; off += part {
		chunks = append(chunks, span{start: off, end: min(off+part, total) - 1})
	}
	if len(chunks) < 2 {
		return fmt.Errorf("expected multiple chunks for %d bytes", total)
	}

	f, err := os.Create(file)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(total); err != nil {
		return err
	}

	fetch := func(start, end int64, headerName, ifRange string, interruptAt int64) (int64, error) {
		want := end - start + 1
		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, address, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set(headerName, fmt.Sprintf("bytes=%d-%d", start, end))
		if ifRange != "" {
			req.Header.Set("If-Range", ifRange)
		}
		resp, err := hc.Do(req)
		if err != nil {
			return 0, err
		}
		if resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			return 0, fmt.Errorf("%s bytes=%d-%d answered %s, want 206", headerName, start, end, resp.Status)
		}
		wantRange := fmt.Sprintf("bytes %d-%d/%d", start, end, total)
		if got := resp.Header.Get("Content-Range"); got != wantRange {
			resp.Body.Close()
			return 0, fmt.Errorf("Content-Range = %q, want %q", got, wantRange)
		}
		if got := resp.Header.Get("ETag"); got != etag {
			resp.Body.Close()
			return 0, fmt.Errorf("ETag = %q, want %q", got, etag)
		}
		if interruptAt > 0 && interruptAt < want {
			buf := make([]byte, interruptAt)
			if _, err := io.ReadFull(resp.Body, buf); err != nil {
				resp.Body.Close()
				return 0, err
			}
			// Interrupt mid-stream before closing the body.
			cancel()
			_ = resp.Body.Close()
			if _, err := f.WriteAt(buf, start); err != nil {
				return 0, err
			}
			return interruptAt, nil
		}
		if resp.ContentLength != want {
			resp.Body.Close()
			return 0, fmt.Errorf("range Content-Length = %d, want %d", resp.ContentLength, want)
		}
		buf := make([]byte, want)
		_, err = io.ReadFull(resp.Body, buf)
		if err == nil {
			var extra [1]byte
			var n int
			n, err = resp.Body.Read(extra[:])
			if n != 0 || !errors.Is(err, io.EOF) {
				resp.Body.Close()
				return 0, fmt.Errorf("expected EOF after %d bytes, got n=%d err=%v", want, n, err)
			}
			err = nil
		}
		resp.Body.Close()
		if err != nil {
			return 0, err
		}
		if _, err := f.WriteAt(buf, start); err != nil {
			return 0, err
		}
		return want, nil
	}

	var (
		g         errgroup.Group
		bytesDone atomic.Int64
		resumed   atomic.Int64
	)
	g.SetLimit(4)
	for i, ch := range chunks {
		g.Go(func() error {
			headerName := "Range"
			if i == 1 {
				headerName = "X-Ms-Range"
			}
			size := ch.end - ch.start + 1
			if (i == 0 || i == len(chunks)/2) && size > part/4 {
				cut := int64(part / 4)
				got, err := fetch(ch.start, ch.end, headerName, "", cut)
				if err != nil {
					return fmt.Errorf("chunk %d initial: %w", i, err)
				}
				if i == 0 {
					pause()
				}
				rem, err := fetch(ch.start+got, ch.end, headerName, etag, 0)
				if err != nil {
					return fmt.Errorf("chunk %d resume: %w", i, err)
				}
				bytesDone.Add(got + rem)
				resumed.Add(1)
				return nil
			}
			got, err := fetch(ch.start, ch.end, headerName, "", 0)
			if err != nil {
				return fmt.Errorf("chunk %d: %w", i, err)
			}
			bytesDone.Add(got)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if got := bytesDone.Load(); got != total {
		return fmt.Errorf("assembled %d bytes, want %d", got, total)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if want := strings.Trim(etag, `"`); sum != want {
		return fmt.Errorf("sha256 %s != ETag %s", sum, want)
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Printf("range-ok chunks=%d resumed=%d bytes=%d sha256=%s\n", len(chunks), resumed.Load(), total, sum)
	return nil
}

func (c client) save(file, key string) error {
	content, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var a answer
	if c.old {
		a, err = c.call(http.MethodPost, v1+"caches", map[string]any{"key": key, "version": version, "cacheSize": len(content)})
	} else if a, err = c.call(http.MethodPost, v2+"CreateCacheEntry", map[string]any{"key": key, "version": version}); err == nil && !a.OK {
		err = errors.New(a.Message)
	}
	if err != nil {
		return err
	}

	upload := v1 + "caches/" + strconv.Itoa(a.CacheID)
	send := func(n int) error {
		off := n * part
		piece := content[off:min(off+part, len(content))]
		if c.old {
			_, err := c.request(http.MethodPatch, os.Getenv("ACTIONS_CACHE_URL")+upload, piece, "Content-Range", fmt.Sprintf("bytes %d-%d/*", off, off+len(piece)-1))
			return err
		}
		_, err := c.request(http.MethodPut, a.UploadURL+"&comp=block&blockid="+url.QueryEscape(blockID(n)), piece)
		return err
	}
	if err := send(0); err != nil {
		return err
	}
	pause()
	var parts errgroup.Group
	parts.SetLimit(4)
	list := "<BlockList><Latest>" + blockID(0) + "</Latest>"
	for n := 1; n*part < len(content); n++ {
		parts.Go(func() error { return send(n) })
		list += "<Latest>" + blockID(n) + "</Latest>"
	}
	if err := parts.Wait(); err != nil {
		return err
	}
	if c.old {
		_, err = c.call(http.MethodPost, upload, map[string]any{"size": len(content)})
		return err
	}
	if _, err := c.request(http.MethodPut, a.UploadURL+"&comp=blocklist", []byte(list+"</BlockList>")); err != nil {
		return err
	}
	a, err = c.call(http.MethodPost, v2+"FinalizeCacheEntryUpload", map[string]any{"key": key, "version": version, "size_bytes": strconv.Itoa(len(content))})
	if err == nil && !a.OK {
		err = errors.New(a.Message)
	}
	return err
}

// blockID is made like in Azure's SDK for JavaScript.
func blockID(n int) string {
	return base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%036d%012d", 0, n))
}

func (c client) call(method, path string, in any) (a answer, err error) {
	base := os.Getenv("ACTIONS_RESULTS_URL")
	if c.old {
		base = os.Getenv("ACTIONS_CACHE_URL")
	}
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			return a, err
		}
	}
	b, err := c.request(method, base+path, body, "Content-Type", "application/json", "Authorization", "Bearer "+os.Getenv("ACTIONS_RUNTIME_TOKEN"))
	if err == nil && len(b) > 0 {
		err = json.Unmarshal(b, &a)
	}
	return a, err
}

// request repeats what got no answer for a few seconds.
func (c client) request(method, address string, body []byte, header ...string) ([]byte, error) {
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		req, err := http.NewRequest(method, address, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			if time.Now().After(end) {
				return nil, err
			}
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil && resp.StatusCode >= 300 {
			err = fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
		}
		return b, err
	}
}

// pause stops in the middle of a transfer until the test lets it go on, see gate in
// the tests.
func pause() {
	dir := os.Getenv("CACHE_GATE")
	if dir == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "started-"+os.Getenv("GITHUB_JOB")), nil, 0o600)
	for {
		if _, err := os.Stat(filepath.Join(dir, "open")); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
