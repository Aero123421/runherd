// Package pki is the server's private certificate authority. It signs one kind
// of certificate for the server and one for agents, and nothing else trusts it.
package pki

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	// ServerName is in the server's certificate whatever its address is, so
	// moving it to another host or address breaks nothing.
	ServerName = "server.runherd.internal"

	agentHost   = ".agent.runherd.internal"
	agentScheme = "runherd-agent"

	caLife     = 10 * 365 * 24 * time.Hour
	serverLife = 30 * 24 * time.Hour
	// AgentLife bounds certificate lifetime. Peer reads also check the
	// requesting machine's current enrollment with the server.
	AgentLife = 48 * time.Hour
	// agentGrace is how long after that the server still knows a machine, so that
	// one that was switched off for a while can renew its certificate.
	agentGrace = 90 * 24 * time.Hour

	keyCA             = "pki.ca"
	keySigning        = "pki.signing"
	keyInitialized    = "pki.initialized"
	initializedMarker = "1"
)

// always is when every certificate becomes valid. The time at which it was made
// would lock machines out whose clock is behind, and all of them once the server's
// clock was ahead just then and has been corrected.
var always = time.Unix(0, 0)

// CA signs certificates and image manifests.
type CA struct {
	cert    *x509.Certificate
	key     crypto.Signer
	signing ed25519.PrivateKey

	mu     sync.Mutex
	server *tls.Certificate
}

// checkPKIPresence inspects a consistent snapshot of the PKI kv keys and fails
// closed when only part of the PKI state is present or the initialization
// marker exists without keys.
func checkPKIPresence(vals map[string][]byte) (caSealed, signingSealed []byte, hasMarker, ready bool, err error) {
	caSealed, hasCA := vals[keyCA]
	signingSealed, hasSigning := vals[keySigning]
	_, hasMarker = vals[keyInitialized]
	switch {
	case !hasCA && !hasSigning && !hasMarker:
		return nil, nil, false, false, nil
	case !hasCA && !hasSigning && hasMarker:
		return nil, nil, true, false, fmt.Errorf("database %s is set, but %s and %s are missing (refusing to regenerate)", keyInitialized, keyCA, keySigning)
	case !hasCA && hasSigning:
		return nil, nil, hasMarker, false, fmt.Errorf("database is missing %s while %s is present (refusing to regenerate)", keyCA, keySigning)
	case hasCA && !hasSigning:
		return nil, nil, hasMarker, false, fmt.Errorf("database is missing %s while %s is present (refusing to regenerate)", keySigning, keyCA)
	default:
		return caSealed, signingSealed, hasMarker, true, nil
	}
}

// Exists reports whether a server has run with this database before. It is an error
// if that one had another master key or if its PKI state is incomplete. It never
// writes to the database, so standbys may call it before leading.
func Exists(ctx context.Context, s *store.Store, box *secrets.Box) (bool, error) {
	vals, traces, err := s.GetValuesOrStateTraces(ctx, keyCA, keySigning, keyInitialized)
	if err != nil {
		return false, err
	}
	caSealed, signingSealed, _, ready, err := checkPKIPresence(vals)
	if err != nil {
		return false, err
	}
	if !ready {
		if len(traces) > 0 {
			return false, preexistingStateError(traces)
		}
		return false, nil
	}
	if _, err := box.Open(keyCA, caSealed); err != nil {
		return false, fmt.Errorf("the server needs the master key that its database was made with: %w", err)
	}
	if _, err := box.Open(keySigning, signingSealed); err != nil {
		return false, fmt.Errorf("the server needs the master key that its database was made with: %w", err)
	}
	return true, nil
}

// Open loads the CA and signing key from the database, or initializes them and
// the initialization marker atomically on first start. Partial or damaged PKI
// state fails closed without regenerating keys. Pre-upgrade databases that have
// both valid keys without the marker are preserved and backfilled with it.
func Open(ctx context.Context, s *store.Store, box *secrets.Box) (*CA, error) {
	return OpenWith(ctx, s, box, nil)
}

// OpenWith behaves like Open and also writes initial in the same atomic
// PutValuesIfAbsent transaction when initializing a fresh database. Existing
// databases (including pre-upgrade ones without pki.initialized) ignore initial
// so missing or tampered state is never silently recreated.
func OpenWith(ctx context.Context, s *store.Store, box *secrets.Box, initial map[string][]byte) (*CA, error) {
	for k, v := range initial {
		if k == "" || k == keyCA || k == keySigning || k == keyInitialized || k == "lead.token" || k == "lead.info" {
			return nil, fmt.Errorf("initial key %q is reserved", k)
		}
		if v == nil {
			return nil, fmt.Errorf("initial key %q value must not be nil", k)
		}
	}
	vals, traces, err := s.GetValuesOrStateTraces(ctx, keyCA, keySigning, keyInitialized)
	if err != nil {
		return nil, err
	}
	caSealed, signingSealed, hasMarker, ready, err := checkPKIPresence(vals)
	if err != nil {
		return nil, err
	}
	if ready {
		return loadAndBackfill(ctx, s, box, caSealed, signingSealed, hasMarker)
	}
	if len(traces) > 0 {
		return nil, preexistingStateError(traces)
	}

	caPlain, err := generateCA()
	if err != nil {
		return nil, err
	}
	ca, err := parseCA(caPlain)
	if err != nil {
		return nil, err
	}
	_, signingKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	seed := signingKey.Seed()
	if err := ca.setSigningSeed(seed); err != nil {
		return nil, err
	}
	sealedCA, err := box.Seal(keyCA, caPlain)
	if err != nil {
		return nil, err
	}
	sealedSigning, err := box.Seal(keySigning, seed)
	if err != nil {
		return nil, err
	}
	toWrite := make(map[string][]byte, len(initial)+3)
	maps.Copy(toWrite, initial)
	toWrite[keyCA] = sealedCA
	toWrite[keySigning] = sealedSigning
	toWrite[keyInitialized] = []byte(initializedMarker)
	err = s.PutValuesIfAbsent(ctx, toWrite)
	if err == nil {
		return ca, nil
	}
	if !errors.Is(err, store.ErrExists) {
		return nil, err
	}
	// Another writer initialized or partially wrote PKI state concurrently;
	// re-read once and either load the winner's keys or fail closed.
	retryVals, retryTraces, retryErr := s.GetValuesOrStateTraces(ctx, keyCA, keySigning, keyInitialized)
	if retryErr != nil {
		return nil, retryErr
	}
	caSealed, signingSealed, hasMarker, ready, retryErr = checkPKIPresence(retryVals)
	if retryErr != nil {
		return nil, retryErr
	}
	if !ready {
		if len(retryTraces) > 0 {
			return nil, preexistingStateError(retryTraces)
		}
		return nil, err
	}
	return loadAndBackfill(ctx, s, box, caSealed, signingSealed, hasMarker)
}

func preexistingStateError(traces []string) error {
	return fmt.Errorf("database already has state (%s) without PKI keys (refusing to regenerate)", strings.Join(traces, ", "))
}

func loadAndBackfill(ctx context.Context, s *store.Store, box *secrets.Box, caSealed, signingSealed []byte, hasMarker bool) (*CA, error) {
	der, err := box.Open(keyCA, caSealed)
	if err != nil {
		return nil, err
	}
	ca, err := parseCA(der)
	if err != nil {
		return nil, err
	}
	seed, err := box.Open(keySigning, signingSealed)
	if err != nil {
		return nil, err
	}
	if err := ca.setSigningSeed(seed); err != nil {
		return nil, err
	}
	if !hasMarker {
		if err := s.PutValuesIfAbsent(ctx, map[string][]byte{keyInitialized: []byte(initializedMarker)}); err != nil && !errors.Is(err, store.ErrExists) {
			return nil, err
		}
	}
	return ca, nil
}

func generateCA() ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial(""),
		Subject:               pkix.Name{CommonName: "Runherd CA"},
		NotBefore:             always,
		NotAfter:              time.Now().Add(caLife),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return json.Marshal([2][]byte{cert, pkcs8})
}

func parseCA(der []byte) (*CA, error) {
	var parts [2][]byte
	if err := json.Unmarshal(der, &parts); err != nil {
		return nil, fmt.Errorf("database %s is invalid: %w", keyCA, err)
	}
	cert, err := x509.ParseCertificate(parts[0])
	if err != nil {
		return nil, fmt.Errorf("database %s certificate is invalid: %w", keyCA, err)
	}
	key, err := x509.ParsePKCS8PrivateKey(parts[1])
	if err != nil {
		return nil, fmt.Errorf("database %s private key is invalid: %w", keyCA, err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("database %s private key cannot sign certificates", keyCA)
	}

	if !cert.IsCA || !cert.BasicConstraintsValid || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, fmt.Errorf("database %s certificate is not a signing CA", keyCA)
	}
	if !cert.MaxPathLenZero || cert.MaxPathLen != 0 {
		return nil, fmt.Errorf("database %s certificate must disallow subordinate CAs (pathLen=0)", keyCA)
	}
	now := time.Now()
	if !cert.NotAfter.After(cert.NotBefore) {
		return nil, fmt.Errorf("database %s certificate has invalid validity window", keyCA)
	}
	if now.Before(cert.NotBefore) {
		return nil, fmt.Errorf("database %s certificate is not yet valid", keyCA)
	}
	if now.After(cert.NotAfter) {
		return nil, fmt.Errorf("database %s certificate has expired", keyCA)
	}
	pub, ok := cert.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(signer.Public()) {
		return nil, fmt.Errorf("database %s certificate and private key do not match", keyCA)
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		return nil, fmt.Errorf("database %s certificate signature is invalid: %w", keyCA, err)
	}
	return &CA{cert: cert, key: signer}, nil
}

func (ca *CA) setSigningSeed(seed []byte) error {
	if len(seed) != ed25519.SeedSize {
		return fmt.Errorf("database %s has invalid seed length %d (expected %d)", keySigning, len(seed), ed25519.SeedSize)
	}
	ca.signing = ed25519.NewKeyFromSeed(seed)
	return nil
}

const serialRandom = 80 // bits

// serial makes the number of a certificate. It begins with the time, so that
// Newer can compare two of them, and is always greater than last, which may be
// empty.
func serial(last string) *big.Int {
	random, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), serialRandom))
	if err != nil {
		panic(err)
	}
	n := big.NewInt(time.Now().UnixMilli())
	if l, ok := new(big.Int).SetString(last, 16); ok { // a clock may have been set back
		if l.Rsh(l, serialRandom); n.Cmp(l) <= 0 {
			n.Add(l, big.NewInt(1))
		}
	}
	return n.Lsh(n, serialRandom).Add(n, random)
}

// Newer reports whether the certificate with the serial number a was issued after
// the one with b.
func Newer(a, b string) bool {
	x, okX := new(big.Int).SetString(a, 16)
	y, okY := new(big.Int).SetString(b, 16)
	return okX && okY && x.Cmp(y) > 0
}

// PEM is the CA's certificate, which is public.
func (ca *CA) PEM() string { return encode("CERTIFICATE", ca.cert.Raw) }

// Fingerprint identifies the CA in join tokens and client configurations.
func (ca *CA) Fingerprint() string { return fingerprint(ca.cert) }

func fingerprint(c *x509.Certificate) string {
	h := sha256.Sum256(c.Raw)
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// IssueAgent signs an agent's first certificate. Only the public key is taken from
// the request; the agent does not get to choose its name.
func (ca *CA) IssueAgent(csrPEM, agentID string) (certPEM, serialNumber string, err error) {
	return ca.issueAgent(csrPEM, agentID, "", time.Now().Add(AgentLife))
}

// RenewAgent signs the successor of the certificate with the serial number last.
func (ca *CA) RenewAgent(csrPEM, agentID, last string) (certPEM, serialNumber string, err error) {
	return ca.issueAgent(csrPEM, agentID, last, time.Now().Add(AgentLife))
}

func (ca *CA) issueAgent(csrPEM, agentID, last string, end time.Time) (certPEM, serialNumber string, err error) {
	block, _ := pem.Decode([]byte(csrPEM))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return "", "", errors.New("not a certificate request")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return "", "", err
	}
	if err := csr.CheckSignature(); err != nil {
		return "", "", err
	}
	if k, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || k.Curve != elliptic.P256() {
		return "", "", errors.New("only P-256 keys are accepted")
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(last),
		Subject:      pkix.Name{CommonName: agentID},
		NotBefore:    always,
		NotAfter:     end,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{agentID + agentHost},
		URIs:         []*url.URL{{Scheme: agentScheme, Opaque: agentID}},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, csr.PublicKey, ca.key)
	if err != nil {
		return "", "", err
	}
	return encode("CERTIFICATE", der), tmpl.SerialNumber.Text(16), nil
}

// ServerTLS is the configuration of the server's listener. Clients may present
// an agent certificate, which Agent checks.
func (ca *CA) ServerTLS() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequestClientCert,
		NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return ca.serverCert()
		},
	}
}

func (ca *CA) serverCert() (*tls.Certificate, error) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if ca.server != nil && time.Until(ca.server.Leaf.NotAfter) > serverLife/3 {
		return ca.server, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(""),
		Subject:      pkix.Name{CommonName: "Runherd server"},
		NotBefore:    always,
		NotAfter:     time.Now().Add(serverLife),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{ServerName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	// The CA comes along so that a machine that only knows its fingerprint can
	// check the chain while it enrolls.
	ca.server = &tls.Certificate{Certificate: [][]byte{der, ca.cert.Raw}, PrivateKey: key, Leaf: leaf}
	return ca.server, nil
}

// Sign signs an image manifest.
func (ca *CA) Sign(message []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ca.signing, message))
}

// SigningKey is the public key for Sign.
func (ca *CA) SigningKey() string {
	return base64.StdEncoding.EncodeToString(ca.signing.Public().(ed25519.PublicKey))
}

// Verify checks a signature made by Sign.
func Verify(publicKey string, message []byte, signature string) error {
	key, err1 := base64.StdEncoding.DecodeString(publicKey)
	sig, err2 := base64.StdEncoding.DecodeString(signature)
	if err1 != nil || err2 != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, message, sig) {
		return errors.New("the signature is not valid")
	}
	return nil
}

// agentIdentity extracts the agent ID and hex serial number from an agent
// certificate, rejecting missing, non-positive, empty, or ambiguous identities.
func agentIdentity(leaf *x509.Certificate) (agentID, serialNumber string) {
	if leaf == nil || leaf.SerialNumber == nil || leaf.SerialNumber.Sign() <= 0 {
		return "", ""
	}
	for _, u := range leaf.URIs {
		if u.Scheme == agentScheme && u.Opaque != "" {
			if agentID != "" {
				return "", ""
			}
			agentID = u.Opaque
		}
	}
	if agentID == "" {
		return "", ""
	}
	return agentID, leaf.SerialNumber.Text(16)
}

// PeerIdentity returns the agent ID and certificate serial number from a
// connection state already verified by PeerTLS.
func PeerIdentity(state *tls.ConnectionState) (agentID, serialNumber string) {
	if state == nil || len(state.PeerCertificates) == 0 {
		return "", ""
	}
	return agentIdentity(state.PeerCertificates[0])
}

// Agent returns which agent a connection to the server belongs to, or "". Callers
// must compare the serial number with their records.
func (ca *CA) Agent(state *tls.ConnectionState) (agentID, serialNumber string) {
	if state == nil || len(state.PeerCertificates) == 0 {
		return "", ""
	}
	leaf := state.PeerCertificates[0]
	now := time.Now()
	if now.Before(ca.cert.NotBefore) || now.After(ca.cert.NotAfter) {
		return "", ""
	}
	if leaf.IsCA || !leaf.NotAfter.After(leaf.NotBefore) || now.Before(leaf.NotBefore) || now.After(leaf.NotAfter.Add(agentGrace)) {
		return "", ""
	}
	if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return "", ""
	}
	if leaf.CheckSignatureFrom(ca.cert) != nil {
		return "", ""
	}
	return agentIdentity(leaf)
}

// NewKey makes an agent's key and the request to have it certified.
func NewKey() (keyPEM, csrPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return "", "", err
	}
	return encode("PRIVATE KEY", der), encode("CERTIFICATE REQUEST", csr), nil
}

// ClientTLS connects to the server. getCert may be nil for clients that sign in
// with a token.
func ClientTLS(caPEM string, getCert func() (*tls.Certificate, error)) (*tls.Config, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(caPEM)) {
		return nil, errors.New("no CA certificate")
	}
	c := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: ServerName}
	if getCert != nil {
		c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return getCert() }
	}
	return c, nil
}

// PinnedTLS connects to a server of which only the CA's fingerprint is known.
func PinnedTLS(caFingerprint string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: ServerName,
		// Verification happens below, against the fingerprint.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			for _, c := range cs.PeerCertificates[1:] {
				if subtle.ConstantTimeCompare([]byte(fingerprint(c)), []byte(caFingerprint)) != 1 {
					continue
				}
				pool := x509.NewCertPool()
				pool.AddCert(c)
				_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: pool, DNSName: ServerName})
				return err
			}
			return errors.New("this is not the server the token was made for")
		},
	}
}

// PeerTLS lets agents talk to each other. Each side checks that the other is an
// agent of the same server.
func PeerTLS(caPEM string, getCert func() (*tls.Certificate, error)) (*tls.Config, error) {
	c, err := ClientTLS(caPEM, getCert)
	if err != nil {
		return nil, err
	}
	pool := c.RootCAs
	c.ClientCAs, c.ClientAuth = pool, tls.RequireAndVerifyClientCert
	c.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return getCert() }
	// Peers are addressed by whatever address they reported, so the name is not
	// compared; what counts is that an agent certificate is presented.
	c.ServerName = ""
	c.InsecureSkipVerify = true
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("the peer has no certificate")
		}
		leaf := cs.PeerCertificates[0]
		if leaf.IsCA {
			return errors.New("the peer certificate must not be a CA")
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			return err
		}
		if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
			return errors.New("the peer certificate cannot sign")
		}
		if id, _ := agentIdentity(leaf); id == "" {
			return errors.New("the peer is not an agent")
		}
		return nil
	}
	return c, nil
}

// PinPeerTLS returns a clone of base (created by PeerTLS) that additionally
// requires the remote peer certificate to be valid for server authentication
// and match agentID and/or serialNumber when non-empty.
func PinPeerTLS(base *tls.Config, agentID, serialNumber string) *tls.Config {
	if base == nil {
		return nil
	}
	c := base.Clone()
	prevVerify := c.VerifyConnection
	pool := c.RootCAs
	nowFn := c.Time
	wantID := agentID
	wantSerial := strings.TrimSpace(serialNumber)
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		if prevVerify == nil && pool == nil {
			return errors.New("the peer CA is not configured")
		}
		if prevVerify != nil {
			if err := prevVerify(cs); err != nil {
				return err
			}
		}
		if len(cs.PeerCertificates) == 0 {
			return errors.New("the peer has no certificate")
		}
		leaf := cs.PeerCertificates[0]
		if leaf.IsCA {
			return errors.New("the peer certificate must not be a CA")
		}
		if pool != nil {
			opts := x509.VerifyOptions{
				Roots:     pool,
				KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			}
			if nowFn != nil {
				opts.CurrentTime = nowFn()
			}
			if _, err := leaf.Verify(opts); err != nil {
				return err
			}
		}
		gotID, gotSerial := agentIdentity(leaf)
		if gotID == "" || gotSerial == "" {
			return errors.New("the peer is not an agent")
		}
		if wantID != "" && gotID != wantID {
			return fmt.Errorf("the peer is agent %q, expected %q", gotID, wantID)
		}
		if wantSerial != "" && !sameSerial(gotSerial, wantSerial) {
			return fmt.Errorf("the peer certificate serial %s does not match expected %s", gotSerial, wantSerial)
		}
		return nil
	}
	return c
}

func sameSerial(a, b string) bool {
	x, okX := new(big.Int).SetString(a, 16)
	y, okY := new(big.Int).SetString(b, 16)
	return okX && okY && x.Sign() > 0 && x.Cmp(y) == 0
}

func encode(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

// Join is what a join token contains.
type Join struct {
	Servers     []string `json:"u"`
	Fingerprint string   `json:"f"`
	ID          string   `json:"i,omitempty"`
	Secret      string   `json:"s"`
}

const joinPrefix = "rhj1."

// String is the form people copy and paste.
func (j Join) String() string {
	b, _ := json.Marshal(j)
	return joinPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// ParseJoin reads a join token.
func ParseJoin(s string) (Join, error) {
	var j Join
	body, ok := strings.CutPrefix(strings.TrimSpace(s), joinPrefix)
	b, err := base64.RawURLEncoding.DecodeString(body)
	if !ok || err != nil || json.Unmarshal(b, &j) != nil || len(j.Servers) == 0 || j.Fingerprint == "" || j.Secret == "" {
		return j, fmt.Errorf("this is not a join token, make one with `runherd machine add` on the server")
	}
	if err := ValidateServerURLs(j.Servers); err != nil {
		return Join{}, fmt.Errorf("this join token has an invalid server URL: %w", err)
	}
	return j, nil
}

// CheckCA verifies the single trust anchor that the agent will persist. The
// TLS connection is pinned separately, before the token is sent.
func (j Join) CheckCA(caPEM string) error {
	block, rest := pem.Decode([]byte(caPEM))
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(strings.TrimSpace(string(rest))) != 0 {
		return errors.New("expected one CA certificate from the server")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !cert.IsCA || fingerprint(cert) != j.Fingerprint {
		return errors.New("the server returned a different CA from the join token")
	}
	return nil
}

// Access is what a client needs to use the admin API, in one string: where the
// server is, how to recognize it, and an API token.
type Access struct {
	Servers     []string `json:"u"`
	Fingerprint string   `json:"f"`
	Token       string   `json:"t"`
}

const accessPrefix = "rht1."

// String is the form people copy and paste.
func (a Access) String() string {
	b, _ := json.Marshal(a)
	return accessPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// ParseAccess reads what String returned.
func ParseAccess(s string) (Access, error) {
	var a Access
	body, ok := strings.CutPrefix(strings.TrimSpace(s), accessPrefix)
	b, err := base64.RawURLEncoding.DecodeString(body)
	if !ok || err != nil || json.Unmarshal(b, &a) != nil || len(a.Servers) == 0 || a.Fingerprint == "" || a.Token == "" {
		return a, errors.New("this is not an access token, make one with `runherd token create` on the server")
	}
	if err := ValidateServerURLs(a.Servers); err != nil {
		return Access{}, fmt.Errorf("this access token has an invalid server URL: %w", err)
	}
	return a, nil
}

// ValidateServerURLs checks every endpoint, including failover addresses.
func ValidateServerURLs(servers []string) error {
	for _, srv := range servers {
		if err := validateAccessServerURL(srv); err != nil {
			return err
		}
	}
	return nil
}

func validateAccessServerURL(raw string) error {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return errors.New("must not be empty or have surrounding whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return errors.New("is not a valid URL")
	}
	if strings.HasPrefix(u.Host, "[") && !strings.Contains(u.Hostname(), ":") {
		return errors.New("is not a valid URL")
	}
	if u.Scheme != "https" {
		return errors.New("must use https://")
	}
	if u.RawPath != "" || strings.TrimRight(u.Path, "/") != "" {
		return errors.New("must not include a path")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return errors.New("must not include a query or fragment")
	}
	if u.Port() != "" || strings.HasSuffix(u.Host, ":") {
		n, err := strconv.Atoi(u.Port())
		if err != nil || n < 1 || n > 65535 {
			return errors.New("port must be between 1 and 65535")
		}
	}
	return nil
}
