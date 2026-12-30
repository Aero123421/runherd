package main

import (
	"bytes"
	"encoding/base64"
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
