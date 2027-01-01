package cache

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
)

func deterministicBytes(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x517cc1b727220a95))
	b := make([]byte, n)
	for i := 0; i < len(b); i += 8 {
		var tmp [8]byte
		binary.LittleEndian.PutUint64(tmp[:], r.Uint64())
		copy(b[i:], tmp[:])
	}
	return b
}

type countingResponseWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (w countingResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.n.Add(int64(n))
	return n, err
}

func (w countingResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// TestSwarmDeltaByteSavings verifies real wire byte savings across both VM
// image Bring (non-streaming) and cache blob open (streaming Fetch) when the
// receiver already holds a prior version with a 64 KiB insertion (QCOW2 shift).
func TestSwarmDeltaByteSavings(t *testing.T) {
	t.Parallel()
	const size = 16 << 20
	v1 := deterministicBytes(11, size)
	ins := deterministicBytes(22, 64<<10)
	v2 := append(append(append([]byte{}, v1[:4<<20]...), ins...), v1[4<<20:]...)
	d1, d2 := digestOf(v1), digestOf(v2)

	for _, streaming := range []bool{false, true} {
		name := "bring_nonstreaming"
		if streaming {
			name = "fetch_streaming"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conf := newAgents(t)
			s := newServer()

			seedConf := conf()
			seedID := peerAgentID(t, seedConf)
			seed := newMachine(t, s, seedConf)
			seed.save("v2", v2)
			// Pre-warm recipe on seed.
			rawRecipe, err := seed.blobs.Recipe(t.Context(), d2)
			if err != nil {
				t.Fatalf("seed Recipe: %v", err)
			}

			var bytesSent atomic.Int64
			var loadSeen atomic.Bool
			seedURL := badPeer(t, seedConf, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(api.HeaderPeerLoad, "0/32")
				loadSeen.Store(true)
				cw := countingResponseWriter{ResponseWriter: w, n: &bytesSent}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == api.PeerBlobPath+d2+api.PeerRecipeSuffix:
					cw.Header().Set("Content-Type", api.PeerRecipeContentType)
					cw.Header().Set("Content-Length", fmt.Sprint(len(rawRecipe)))
					cw.WriteHeader(http.StatusOK)
					_, _ = cw.Write(rawRecipe)
				case r.Method == http.MethodPost && r.URL.Path == api.PeerChunksPath:
					var req api.PeerChunksRequest
					if err := decodeJSONBody(r.Body, &req); err != nil {
						http.Error(cw, err.Error(), http.StatusBadRequest)
						return
					}
					cw.Header().Set("Content-Type", api.PeerChunksContentType)
					cw.WriteHeader(http.StatusOK)
					var hdr [37]byte
					for _, ch := range req.Chunks {
						cd, ok := blob.ParseChunkDigest(ch)
						if !ok {
							http.Error(cw, "bad digest", http.StatusBadRequest)
							return
						}
						rc, sz, err := seed.blobs.OpenChunk(cd, req.Blob)
						if err != nil {
							hdr[0] = api.PeerChunkMissing
							copy(hdr[1:33], cd[:])
							binary.BigEndian.PutUint32(hdr[33:37], 0)
							_, _ = cw.Write(hdr[:])
							continue
						}
						hdr[0] = api.PeerChunkOK
						copy(hdr[1:33], cd[:])
						binary.BigEndian.PutUint32(hdr[33:37], uint32(sz))
						_, _ = cw.Write(hdr[:])
						_, _ = io.Copy(cw, io.LimitReader(rc, sz))
						_ = rc.Close()
					}
				default:
					http.Error(cw, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
				}
			})

			recv := newMachine(t, s, conf())
			recv.save("v1", v1)
			if _, err := recv.blobs.Recipe(t.Context(), d1); err != nil {
				t.Fatalf("recv Recipe(v1): %v", err)
			}

			sources := []api.BlobSource{{Agent: seedID, URL: seedURL + d2, Tier: "ssd", Mode: "dedicated"}}
			var got []byte
			if streaming {
				f, _, err := recv.open(t.Context(), d2, int64(len(v2)), sources)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				got, err = io.ReadAll(f)
				f.Close()
				if err != nil {
					t.Fatalf("ReadAll: %v", err)
				}
			} else {
				if err := recv.Bring(t.Context(), d2, int64(len(v2)), sources); err != nil {
					t.Fatalf("Bring: %v", err)
				}
				f, err := recv.blobs.Open(d2)
				if err != nil {
					t.Fatal(err)
				}
				got, err = io.ReadAll(f)
				f.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			equal(t, "v2 payload", got, v2)
			sent := bytesSent.Load()
			// Only changed chunk(s) around the 64 KiB insertion + tiny recipe should traverse the wire.
			maxAllowed := int64(len(v2)) / 3
			if sent >= maxAllowed || sent == 0 {
				t.Fatalf("sent %d bytes for %d-byte v2 (%.1f%%), want between 1 and %d bytes", sent, len(v2), float64(sent)*100/float64(len(v2)), maxAllowed)
			}
			if !loadSeen.Load() {
				t.Error("expected X-Runherd-Peer-Load header exchange")
			}
			t.Logf("%s: transferred %d of %d bytes (%.1f%% of logical size, %.1f%% saved)", name, sent, len(v2), float64(sent)*100/float64(len(v2)), (1-float64(sent)/float64(len(v2)))*100)
		})
	}
}

// TestSwarmMixedLegacyAndNewPeers verifies:
//  1. A pool of only v0.1.x peers (404 on /recipe) falls back to bounded
//     parallel HTTP Range striping across multiple seeds.
//  2. A mixed pool (new peer for /recipe + v0.1.x peer for Range chunks) reuses
//     local v1 chunks and downloads changed chunks from the v0.1.x peer.
//  3. A legacy v0.1.x client reading GET + Range from new ServePeers succeeds.
func TestSwarmMixedLegacyAndNewPeers(t *testing.T) {
	t.Parallel()
	const size = 8 << 20
	v1 := deterministicBytes(33, size)
	v2 := append([]byte{}, v1...)
	// Modify 100 bytes near offset 4 MiB so most FastCDC chunks match v1.
	for i := range 100 {
		v2[(4<<20)+i] ^= 0xa5
	}
	d1, d2 := digestOf(v1), digestOf(v2)

	conf := newAgents(t)
	s := newServer()

	legacyHandler := func(data []byte, hits *atomic.Int32, bytesSent *atomic.Int64) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != api.PeerBlobPath+digestOf(data) {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			hits.Add(1)
			cw := countingResponseWriter{ResponseWriter: w, n: bytesSent}
			http.ServeContent(cw, r, "", time.Time{}, bytes.NewReader(data))
		}
	}

	// Subcase 1: two legacy v0.1.x peers -> parallel Range across both.
	var h1, h2 atomic.Int32
	var b1, b2 atomic.Int64
	leg1Conf, leg2Conf := conf(), conf()
	leg1URL := badPeer(t, leg1Conf, legacyHandler(v2, &h1, &b1))
	leg2URL := badPeer(t, leg2Conf, legacyHandler(v2, &h2, &b2))

	cli1 := newMachine(t, s, conf())
	sources1 := []api.BlobSource{
		{Agent: peerAgentID(t, leg1Conf), URL: leg1URL + d2, Tier: "ssd", Mode: "dedicated"},
		{Agent: peerAgentID(t, leg2Conf), URL: leg2URL + d2, Tier: "ssd", Mode: "dedicated"},
	}
	if err := cli1.Bring(t.Context(), d2, int64(len(v2)), sources1); err != nil {
		t.Fatalf("legacy parallel Range Bring: %v", err)
	}
	f, err := cli1.blobs.Open(d2)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	equal(t, "legacy parallel payload", got, v2)
	if h1.Load() == 0 || h2.Load() == 0 {
		t.Errorf("expected parallel Range across both legacy peers, got hits leg1=%d leg2=%d", h1.Load(), h2.Load())
	}

	// Subcase 2: mixed pool (new peer serves recipe only, drops chunks -> 404; legacy serves Range).
	newSeedConf := conf()
	newSeed := newMachine(t, s, newSeedConf)
	newSeed.save("v2", v2)
	rawRecipe, err := newSeed.blobs.Recipe(t.Context(), d2)
	if err != nil {
		t.Fatal(err)
	}
	mixedNewURL := badPeer(t, newSeedConf, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == api.PeerBlobPath+d2+api.PeerRecipeSuffix {
			w.Header().Set("Content-Type", api.PeerRecipeContentType)
			w.Header().Set("Content-Length", fmt.Sprint(len(rawRecipe)))
			_, _ = w.Write(rawRecipe)
			return
		}
		http.Error(w, "no chunks", http.StatusNotFound)
	})
	var legHits atomic.Int32
	var legBytes atomic.Int64
	leg3Conf := conf()
	leg3URL := badPeer(t, leg3Conf, legacyHandler(v2, &legHits, &legBytes))

	cli2 := newMachine(t, s, conf())
	cli2.save("v1", v1)
	if _, err := cli2.blobs.Recipe(t.Context(), d1); err != nil {
		t.Fatal(err)
	}
	sources2 := []api.BlobSource{
		{Agent: peerAgentID(t, newSeedConf), URL: mixedNewURL + d2, Tier: "ssd"},
		{Agent: peerAgentID(t, leg3Conf), URL: leg3URL + d2, Tier: "ssd"},
	}
	if err := cli2.Bring(t.Context(), d2, int64(len(v2)), sources2); err != nil {
		t.Fatalf("mixed peer Bring: %v", err)
	}
	if legBytes.Load() >= int64(len(v2))/2 {
		t.Errorf("mixed peer fetched %d bytes of %d (expected delta savings)", legBytes.Load(), len(v2))
	}
	t.Logf("mixed new-recipe + v0.1.x-range: transferred %d of %d bytes (%.1f%% saved)", legBytes.Load(), len(v2), (1-float64(legBytes.Load())/float64(len(v2)))*100)

	// Subcase 3: legacy v0.1.x HTTP client reading GET + Range from new ServePeers.
	serveURL := newSeed.servePeers()
	legClient := peerClient(conf())
	defer legClient.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, serveURL+d2, nil)
	req.Header.Set("Range", "bytes=1024-4095")
	resp, err := legClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("legacy Range GET got %s", resp.Status)
	}
	if resp.Header.Get(api.HeaderPeerLoad) == "" {
		t.Error("expected X-Runherd-Peer-Load header on ServePeers Range response")
	}
	equal(t, "legacy Range bytes", body, v2[1024:4096])
}

// TestSwarmForgedRecipeFallback verifies that a peer serving a valid-format
// recipe whose chunks match their individual hashes but assemble to the wrong
// whole-blob digest is caught before publish, blacklisted, and replaced by an
// honest seed via parallel Range fallback.
func TestSwarmForgedRecipeFallback(t *testing.T) {
	t.Parallel()
	const size = 4 << 20
	honest := deterministicBytes(77, size)
	forged := slices.Clone(honest)
	forged[len(forged)-5] ^= 0xff // inside heldBack tail

	digest := digestOf(honest)
	_, forgedDescs, err := blob.IndexCDC(bytes.NewReader(forged))
	if err != nil {
		t.Fatal(err)
	}
	forgedRaw, err := blob.EncodeRecipe(int64(len(forged)), forgedDescs)
	if err != nil {
		t.Fatal(err)
	}
	forgedOffs := blob.RecipeOffsets(forgedDescs)
	forgedByHash := map[[32]byte]int{}
	for i, d := range forgedDescs {
		forgedByHash[d.Digest] = i
	}

	conf := newAgents(t)
	s := newServer()

	liarConf := conf()
	liarID := peerAgentID(t, liarConf)
	liarURL := badPeer(t, liarConf, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == api.PeerBlobPath+digest+api.PeerRecipeSuffix:
			w.Header().Set("Content-Type", api.PeerRecipeContentType)
			w.Header().Set("Content-Length", fmt.Sprint(len(forgedRaw)))
			_, _ = w.Write(forgedRaw)
		case r.URL.Path == api.PeerChunksPath:
			var req api.PeerChunksRequest
			_ = decodeJSONBody(r.Body, &req)
			w.Header().Set("Content-Type", api.PeerChunksContentType)
			var hdr [37]byte
			for _, ch := range req.Chunks {
				cd, _ := blob.ParseChunkDigest(ch)
				i := forgedByHash[cd]
				hdr[0] = api.PeerChunkOK
				copy(hdr[1:33], cd[:])
				binary.BigEndian.PutUint32(hdr[33:37], forgedDescs[i].Size)
				_, _ = w.Write(hdr[:])
				_, _ = w.Write(forged[forgedOffs[i] : forgedOffs[i]+int64(forgedDescs[i].Size)])
			}
		default:
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(forged))
		}
	})

	honestConf := conf()
	honestID := peerAgentID(t, honestConf)
	honestURL := badPeer(t, honestConf, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == api.PeerBlobPath+digest {
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(honest))
			return
		}
		http.Error(w, "no recipe", http.StatusNotFound)
	})

	// Only liar -> rejected, nothing leaked.
	cliBad := newMachine(t, s, conf())
	err = cliBad.Bring(t.Context(), digest, int64(len(honest)), []api.BlobSource{{Agent: liarID, URL: liarURL + digest, Tier: "ssd"}})
	if err == nil {
		t.Fatal("expected forged-only peer transfer to fail")
	}
	if _, blobs, _, _ := cliBad.blobs.Changes(0); len(blobs) != 0 {
		t.Fatalf("forged blob leaked into store: %v", blobs)
	}

	// Liar + honest -> falls back to honest peer cleanly.
	cli := newMachine(t, s, conf())
	sources := []api.BlobSource{
		{Agent: liarID, URL: liarURL + digest, Tier: "ssd", SameSubnet: true, Mode: "dedicated"},
		{Agent: honestID, URL: honestURL + digest, Tier: "hdd", Mode: "schedule"},
	}
	if err := cli.Bring(t.Context(), digest, int64(len(honest)), sources); err != nil {
		t.Fatalf("Bring with liar+honest failed: %v", err)
	}
	f, err := cli.blobs.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	equal(t, "honest fallback", got, honest)

	// A streaming lookup returns before final verification. A subsequent
	// lookup must retain the first transfer's rejection across callers.
	stream := newMachine(t, s, conf())
	f, _, err = stream.open(t.Context(), digest, int64(len(honest)), sources[:1])
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, f)
	f.Close()
	if !errors.Is(err, blob.ErrBadRecipe) {
		t.Fatalf("stream completion = %v, want bad recipe", err)
	}
	if !stream.stats.rejectedRecipes(digest, sources, map[string]bool{}) {
		t.Fatal("stream did not remember the rejected recipe")
	}
	f, _, err = stream.open(t.Context(), digest, int64(len(honest)), sources)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "stream retry", got, honest)
}

// TestSwarmCorruptChunkRetry verifies that a single corrupt chunk from peer A
// is rejected, peer A is penalized, and the chunk is re-fetched from peer B.
func TestSwarmCorruptChunkRetry(t *testing.T) {
	t.Parallel()
	const size = 4 << 20
	data := deterministicBytes(88, size)
	digest := digestOf(data)

	conf := newAgents(t)
	s := newServer()

	goodConf := conf()
	goodID := peerAgentID(t, goodConf)
	good := newMachine(t, s, goodConf)
	good.save("d", data)
	goodURL := good.servePeers()
	rawRecipe, err := good.blobs.Recipe(t.Context(), digest)
	if err != nil {
		t.Fatal(err)
	}

	var badServed atomic.Int32
	badConf := conf()
	badID := peerAgentID(t, badConf)
	badURL := badPeer(t, badConf, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case api.PeerBlobPath + digest + api.PeerRecipeSuffix:
			w.Header().Set("Content-Type", api.PeerRecipeContentType)
			_, _ = w.Write(rawRecipe)
		case api.PeerChunksPath:
			var req api.PeerChunksRequest
			_ = decodeJSONBody(r.Body, &req)
			w.Header().Set("Content-Type", api.PeerChunksContentType)
			var hdr [37]byte
			for _, ch := range req.Chunks {
				cd, _ := blob.ParseChunkDigest(ch)
				rc, sz, err := good.blobs.OpenChunk(cd, digest)
				if err != nil {
					hdr[0] = api.PeerChunkMissing
					copy(hdr[1:33], cd[:])
					binary.BigEndian.PutUint32(hdr[33:37], 0)
					_, _ = w.Write(hdr[:])
					continue
				}
				buf, _ := io.ReadAll(rc)
				_ = rc.Close()
				if badServed.Add(1) == 1 {
					buf[0] ^= 0xff
				}
				hdr[0] = api.PeerChunkOK
				copy(hdr[1:33], cd[:])
				binary.BigEndian.PutUint32(hdr[33:37], uint32(sz))
				_, _ = w.Write(hdr[:])
				_, _ = w.Write(buf)
			}
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	})

	cli := newMachine(t, s, conf())
	sources := []api.BlobSource{
		{Agent: badID, URL: badURL + digest, Tier: "ssd", SameSubnet: true},
		{Agent: goodID, URL: goodURL + digest, Tier: "ssd"},
	}
	if err := cli.Bring(t.Context(), digest, int64(len(data)), sources); err != nil {
		t.Fatalf("Bring with corrupt chunk retry failed: %v", err)
	}
	f, err := cli.blobs.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	equal(t, "recovered payload", got, data)
}

// TestSwarmEndpointsEnforceMembershipBeforeSlot verifies /recipe, /have, and
// POST /peer/v1/chunks reject unauthorized peers with 403 even when all
// maxPeerStreams slots are occupied.
func TestSwarmEndpointsEnforceMembershipBeforeSlot(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	host := newMachine(t, s, conf())
	content := deterministicBytes(99, 24<<20) // larger than loopback socket buffers
	host.save("k", content)
	baseURL := host.servePeers()
	digest := digestOf(content)
	origin, err := peerOrigin(baseURL)
	if err != nil {
		t.Fatal(err)
	}

	good := conf()
	revoked := conf()
	goodID, goodSerial := peerCertInfo(t, good)
	s.set(func() {
		s.peerCheck = func(_ context.Context, req api.PeerCheckRequest) (api.PeerCheckResponse, error) {
			return api.PeerCheckResponse{Allowed: req.AgentID == goodID && req.CertSerial == goodSerial}, nil
		}
	})

	goodClient := peerClient(good)
	defer goodClient.CloseIdleConnections()
	revokedClient := peerClient(revoked)
	defer revokedClient.CloseIdleConnections()

	// Saturate all stream slots.
	var open []*http.Response
	defer func() {
		for _, r := range open {
			r.Body.Close()
		}
	}()
	for range maxPeerStreams {
		resp, err := goodClient.Get(baseURL + digest)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("slot fill got %s", resp.Status)
		}
		open = append(open, resp)
	}

	// Revoked peer receives 403 on all new endpoints despite saturated slots.
	for _, tc := range []struct {
		method string
		url    string
		body   string
	}{
		{http.MethodGet, baseURL + digest + api.PeerRecipeSuffix, ""},
		{http.MethodGet, baseURL + digest + api.PeerHaveSuffix, ""},
		{http.MethodPost, origin + api.PeerChunksPath, fmt.Sprintf(`{"blob":%q,"chunks":[%q]}`, digest, digest)},
	} {
		var body io.Reader
		if tc.body != "" {
			body = strings.NewReader(tc.body)
		}
		req, _ := http.NewRequestWithContext(t.Context(), tc.method, tc.url, body)
		resp, err := revokedClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s revoked peer got %s, want 403", tc.method, tc.url, resp.Status)
		}
	}

	// Authorized peer still gets 200 on /recipe, 204 X-Runherd-Have: all on /have,
	// and 503 with X-Runherd-Peer-Load on POST /peer/v1/chunks (slots full).
	resp, err := goodClient.Get(baseURL + digest + api.PeerRecipeSuffix)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get(api.HeaderPeerLoad) == "" {
		t.Errorf("authorized /recipe got %s load=%q", resp.Status, resp.Header.Get(api.HeaderPeerLoad))
	}
	resp, err = goodClient.Get(baseURL + digest + api.PeerHaveSuffix)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get(api.HeaderPeerHave) != "all" {
		t.Errorf("authorized /have got %s have=%q", resp.Status, resp.Header.Get(api.HeaderPeerHave))
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+api.PeerChunksPath, strings.NewReader(fmt.Sprintf(`{"blob":%q,"chunks":[%q]}`, digest, digest)))
	resp, err = goodClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(api.HeaderPeerLoad) == "" {
		t.Errorf("saturated /chunks got %s load=%q, want 503", resp.Status, resp.Header.Get(api.HeaderPeerLoad))
	}
}

// TestSwarmCancelStopsPromptly checks cancellation during a stalled chunk transfer.
func TestSwarmCancelStopsPromptly(t *testing.T) {
	t.Parallel()
	const size = 4 << 20
	data := deterministicBytes(123, size)
	digest := digestOf(data)

	conf := newAgents(t)
	s := newServer()
	seedConf := conf()
	seed := newMachine(t, s, seedConf)
	seed.save("d", data)
	rawRecipe, err := seed.blobs.Recipe(t.Context(), digest)
	if err != nil {
		t.Fatal(err)
	}
	stalled := make(chan struct{})
	stallURL := badPeer(t, seedConf, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == api.PeerBlobPath+digest+api.PeerRecipeSuffix {
			w.Header().Set("Content-Type", api.PeerRecipeContentType)
			_, _ = w.Write(rawRecipe)
			return
		}
		select {
		case <-stalled:
		default:
			close(stalled)
		}
		<-r.Context().Done()
	})
	cli := newMachine(t, s, conf())
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-stalled
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	begun := time.Now()
	err = cli.Bring(ctx, digest, int64(len(data)), []api.BlobSource{{Agent: peerAgentID(t, seedConf), URL: stallURL + digest, Tier: "ssd"}})
	if err == nil || time.Since(begun) > 3*time.Second {
		t.Fatalf("cancel took %v, err = %v", time.Since(begun), err)
	}
	if _, blobs, _, _ := cli.blobs.Changes(0); len(blobs) != 0 {
		t.Fatalf("canceled transfer leaked blobs: %v", blobs)
	}
}

func decodeJSONBody(r io.Reader, out any) error {
	b, err := io.ReadAll(io.LimitReader(r, maxMessage))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// TestSwarmInFlightRelay verifies that a second leecher can fetch /recipe,
// /have bitfield, and already-verified chunks from Leecher 1 while Leecher 1's
// Assemble transfer is still in flight.
func TestSwarmInFlightRelay(t *testing.T) {
	t.Parallel()
	const size = 6 << 20
	data := deterministicBytes(444, size)
	digest := digestOf(data)
	_, descs, err := blob.IndexCDC(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	rawRecipe, err := blob.EncodeRecipe(int64(len(data)), descs)
	if err != nil {
		t.Fatal(err)
	}
	offs := blob.RecipeOffsets(descs)
	if len(descs) < 2 {
		t.Fatalf("expected >= 2 chunks, got %d", len(descs))
	}

	conf := newAgents(t)
	s := newServer()

	l1Conf := conf()
	l1 := newMachine(t, s, l1Conf)
	l1URL := l1.servePeers()
	l1Origin, err := peerOrigin(l1URL)
	if err != nil {
		t.Fatal(err)
	}

	chunk0Ready := make(chan struct{})
	releaseRest := make(chan struct{})
	var l1Done = make(chan error, 1)
	go func() {
		f, err := l1.blobs.Assemble(t.Context(), blob.AssembleOptions{
			Digest:      digest,
			Size:        int64(len(data)),
			FetchRecipe: func(context.Context) ([]byte, error) { return rawRecipe, nil },
			FetchChunks: func(_ context.Context, missing []blob.ChunkRange, put func(idx int, r io.Reader) error) error {
				for _, m := range missing {
					if m.Index == 0 {
						if err := put(m.Index, bytes.NewReader(data[m.Offset:m.Offset+int64(m.Size)])); err != nil {
							return err
						}
						close(chunk0Ready)
						<-releaseRest
						continue
					}
					if err := put(m.Index, bytes.NewReader(data[m.Offset:m.Offset+int64(m.Size)])); err != nil {
						return err
					}
				}
				return nil
			},
		})
		if err == nil {
			_, err = io.ReadAll(f)
			f.Close()
		}
		l1Done <- err
	}()

	<-chunk0Ready
	cli := peerClient(conf())
	defer cli.CloseIdleConnections()

	// /recipe is available while in flight.
	resp, err := cli.Get(l1URL + digest + api.PeerRecipeSuffix)
	if err != nil {
		t.Fatal(err)
	}
	gotRecipe, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotRecipe, rawRecipe) {
		t.Fatalf("in-flight /recipe got %s len=%d", resp.Status, len(gotRecipe))
	}

	// /have reports chunk 0 verified and remaining chunks missing.
	resp, err = cli.Get(l1URL + digest + api.PeerHaveSuffix)
	if err != nil {
		t.Fatal(err)
	}
	bits, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(bits) == 0 || bits[0]&0x80 == 0 {
		t.Fatalf("in-flight /have got %s bits=%x", resp.Status, bits)
	}

	// POST /peer/v1/chunks relays verified chunk 0 while transfer is still open.
	c0Str := blob.ChunkDigestString(descs[0].Digest)
	reqBody := fmt.Sprintf(`{"blob":%q,"chunks":[%q]}`, digest, c0Str)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, l1Origin+api.PeerChunksPath, strings.NewReader(reqBody))
	resp, err = cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var hdr [37]byte
	if _, err := io.ReadFull(resp.Body, hdr[:]); err != nil {
		resp.Body.Close()
		t.Fatalf("read chunk header: %v", err)
	}
	sz := binary.BigEndian.Uint32(hdr[33:37])
	gotChunk := make([]byte, sz)
	if _, err := io.ReadFull(resp.Body, gotChunk); err != nil {
		resp.Body.Close()
		t.Fatalf("read chunk body: %v", err)
	}
	resp.Body.Close()
	if hdr[0] != api.PeerChunkOK || sz != descs[0].Size {
		t.Fatalf("in-flight chunk 0 frame status=%d sz=%d want %d", hdr[0], sz, descs[0].Size)
	}
	equal(t, "in-flight relayed chunk 0", gotChunk, data[offs[0]:offs[0]+int64(descs[0].Size)])

	close(releaseRest)
	if err := <-l1Done; err != nil {
		t.Fatalf("l1 assembly failed: %v", err)
	}
}

// Sparse images can contain the same chunk at many offsets. Each frame must
// advance the matching position even when every requested digest is identical.
func TestSwarmRepeatedChunks(t *testing.T) {
	t.Parallel()
	data := make([]byte, 6*blob.MaxChunkSize)
	digest := digestOf(data)
	conf := newAgents(t)
	s := newServer()
	seedConf := conf()
	seed := newMachine(t, s, seedConf)
	seed.save("zeros", data)
	sources := []api.BlobSource{{Agent: peerAgentID(t, seedConf), URL: seed.servePeers() + digest, Tier: "ssd"}}
	recv := newMachine(t, s, conf())
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := recv.Bring(ctx, digest, int64(len(data)), sources); err != nil {
		t.Fatal(err)
	}
	f, err := recv.blobs.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("sparse image read %d bytes, want %d: %v", len(got), len(data), err)
	}
}

func TestSwarmBusyPeer(t *testing.T) {
	for _, stage := range []string{"recipe", "chunks"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			data := deterministicBytes(91, blob.MinChunkedBlob)
			digest := digestOf(data)
			_, descs, err := blob.IndexCDC(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			raw, err := blob.EncodeRecipe(int64(len(data)), descs)
			if err != nil {
				t.Fatal(err)
			}
			conf := newAgents(t)
			seedConf := conf()
			var recipes, batches, whole atomic.Int32
			url := badPeer(t, seedConf, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case api.PeerBlobPath + digest + api.PeerRecipeSuffix:
					recipes.Add(1)
					if stage == "recipe" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("Content-Type", api.PeerRecipeContentType)
					_, _ = w.Write(raw)
				case api.PeerChunksPath:
					if batches.Add(1) == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					writeChunkBatch(t, w, r, data, descs)
				default:
					whole.Add(1)
					http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
				}
			})
			recv := newMachine(t, newServer(), conf())
			sources := []api.BlobSource{{Agent: peerAgentID(t, seedConf), URL: url + digest}}
			start := time.Now()
			if err := recv.Bring(t.Context(), digest, int64(len(data)), sources); err != nil {
				t.Fatal(err)
			}
			if recipes.Load() != 1 || stage == "recipe" && whole.Load() != 1 ||
				stage == "chunks" && (batches.Load() < 2 || time.Since(start) < 400*time.Millisecond || whole.Load() != 0) {
				t.Fatalf("recipes=%d batches=%d whole=%d elapsed=%v", recipes.Load(), batches.Load(), whole.Load(), time.Since(start))
			}
		})
	}
}

func writeChunkBatch(t *testing.T, w http.ResponseWriter, r *http.Request, data []byte, descs []blob.ChunkDesc) {
	t.Helper()
	var req api.PeerChunksRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		t.Error(err)
		return
	}
	offs := blob.RecipeOffsets(descs)
	w.Header().Set("Content-Type", api.PeerChunksContentType)
	for _, name := range req.Chunks {
		d, ok := blob.ParseChunkDigest(name)
		i := slices.IndexFunc(descs, func(c blob.ChunkDesc) bool { return c.Digest == d })
		if !ok || i < 0 {
			t.Errorf("unexpected chunk %q", name)
			return
		}
		var h [37]byte
		h[0] = api.PeerChunkOK
		copy(h[1:], d[:])
		binary.BigEndian.PutUint32(h[33:], descs[i].Size)
		_, _ = w.Write(h[:])
		_, _ = w.Write(data[offs[i] : offs[i]+int64(descs[i].Size)])
	}
}

// An alternate peer may have evicted the last chunk by the time a slow
// primary triggers a speculative request. Only a verified copy may win.
func TestSwarmMissingHedgeKeepsPrimary(t *testing.T) {
	t.Parallel()
	data := deterministicBytes(50, blob.MinChunkSize)
	_, descs, err := blob.IndexCDC(bytes.NewReader(data))
	if err != nil || len(descs) != 1 {
		t.Fatalf("descs=%d, err=%v", len(descs), err)
	}
	conf := newAgents(t)
	primary, spare := conf(), conf()
	hedged := make(chan struct{}, 1)
	var requests atomic.Int32
	primaryURL := badPeer(t, primary, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		select {
		case <-hedged:
		case <-r.Context().Done():
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
		writeChunkBatch(t, w, r, data, descs)
	})
	spareURL := badPeer(t, spare, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", api.PeerChunksContentType)
		var h [37]byte
		h[0] = api.PeerChunkMissing
		copy(h[1:], descs[0].Digest[:])
		_, _ = w.Write(h[:])
		_ = http.NewResponseController(w).Flush()
		select {
		case hedged <- struct{}{}:
		default:
		}
	})
	digest := digestOf(data)
	sources := []api.BlobSource{
		{Agent: peerAgentID(t, primary), URL: primaryURL + digest, Tier: "ssd", SameSubnet: true},
		{Agent: peerAgentID(t, spare), URL: spareURL + digest, Tier: "hdd", Mode: "shared"},
	}
	missing := []blob.ChunkRange{{Index: 0, Size: descs[0].Size, Digest: descs[0].Digest}}
	recv := newMachine(t, newServer(), conf())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err = recv.fetchChunksSwarm(ctx, digest, int64(len(data)), sources, missing, false, nil, func(idx int, r io.Reader) error {
		got, err := io.ReadAll(r)
		if err != nil || idx != 0 || !bytes.Equal(got, data) {
			return fmt.Errorf("chunk %d: received %d bytes, err=%v", idx, len(got), err)
		}
		return nil
	})
	if err != nil || requests.Load() != 1 {
		t.Fatalf("primary requests=%d, transfer err=%v", requests.Load(), err)
	}
}
