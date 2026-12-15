// Package seal implements Fase 2 of the decentralisation design: the node
// seal and signed audit checkpoints (docs/operations/node-seal.md).
//
// Fase 1 made the audit chain internally verifiable, but its hash is
// unkeyed: anyone with write access to the whole database can recompute a
// self-consistent chain from genesis. Fase 2 binds the chain head to a
// key the database does not hold:
//
//   - Each node (instance, later each facility) owns an Ed25519 key pair.
//     The private key lives OUTSIDE the database, in a file the operator
//     supplies (SIGAP_NODE_KEY_FILE, mode 0600) or, less preferably, in
//     SIGAP_NODE_PRIVATE_KEY. It is never stored in the database, never
//     logged, and never printed by any tool in this package.
//   - A checkpoint is a canonical-JSON statement "node X, at time T, the
//     audit chain head was seq N with hash H", signed with that key and
//     chained to the previous checkpoint's hash. Only the head hash
//     leaves the server: a checkpoint contains no audit content and no
//     patient data.
//   - Public keys are published for third-party verification (JWKS-shaped
//     discovery, GET /.well-known/sigap-keys) with a kid derived from the
//     key itself, so rotation never invalidates old checkpoints: each
//     checkpoint names the kid that signed it, and retired keys stay
//     published with status "retired" (or "revoked" after a compromise).
//
// Claim boundary, exactly: a checkpoint proves the chain was not changed
// AFTER the checkpoint was taken (any rewrite that alters history at or
// before head_seq changes the head hash and breaks the signature's
// statement). It does not prove the events in the chain are true or
// complete. Completeness comes from the audit writer, not from sealing.
//
// Ed25519 was chosen over ECDSA P-256 (the design allowed either):
// deterministic signatures, no parameter choices to get wrong, 32-byte
// keys, and full support in the Go standard library (crypto/ed25519).
// The symmetric SIGAP_SIGNING_SECRET (HMAC) is deliberately NOT used
// here: a shared secret can never prove anything to a third party.
package seal

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Algorithm is the only signature algorithm Fase 2 defines. It is carried
// in every checkpoint and key document so a future algorithm can coexist
// instead of silently changing the meaning of old signatures.
const Algorithm = "Ed25519"

// CheckpointType is the canonical payload's type discriminator.
const CheckpointType = "sigap.audit_checkpoint"

// CheckpointVersion is the canonical payload format version.
const CheckpointVersion = 1

// KeyID derives the kid for a public key: the first 32 hex characters of
// SHA-256 over the raw 32-byte public key. Deriving it from the key means
// a kid can never be reassigned to a different key by configuration
// mistake — the same key always has the same kid, on every node.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])[:32]
}

// PublicKey is one published node key, JWKS-shaped (RFC 7517/8037: kty
// OKP, crv Ed25519, x = base64url raw public key) plus SIGAP's status
// field. Status is "active" (signs new checkpoints), "retired" (rotated
// away, still verifies old checkpoints) or "revoked" (compromised;
// checkpoints signed after the revocation time must not be trusted).
type PublicKey struct {
	KID    string `json:"kid"`
	KTY    string `json:"kty"`
	CRV    string `json:"crv"`
	Alg    string `json:"alg"`
	Use    string `json:"use"`
	X      string `json:"x"`
	Status string `json:"status"`
	// NodeID is the node this key belongs to, when known. Optional in
	// operator-supplied key files; checkpoint rows always carry it.
	NodeID string `json:"node_id,omitempty"`
}

// NewPublicKey renders pub in discovery form with the given status.
func NewPublicKey(pub ed25519.PublicKey, status, nodeID string) PublicKey {
	if status == "" {
		status = "active"
	}
	return PublicKey{
		KID:    KeyID(pub),
		KTY:    "OKP",
		CRV:    "Ed25519",
		Alg:    "EdDSA",
		Use:    "sig",
		X:      base64.RawURLEncoding.EncodeToString(pub),
		Status: status,
		NodeID: nodeID,
	}
}

// Decode returns the raw public key, verifying the JWK shape and that the
// kid actually belongs to the key material. A key document whose kid was
// edited to point at another key is rejected, not trusted.
func (k PublicKey) Decode() (ed25519.PublicKey, error) {
	if k.KTY != "OKP" || k.CRV != "Ed25519" {
		return nil, fmt.Errorf("seal: unsupported key type kty=%q crv=%q (want OKP/Ed25519)", k.KTY, k.CRV)
	}
	raw, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil {
		return nil, fmt.Errorf("seal: decode public key %s: %w", k.KID, err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("seal: public key %s is %d bytes, want %d", k.KID, len(raw), ed25519.PublicKeySize)
	}
	pub := ed25519.PublicKey(raw)
	if want := KeyID(pub); k.KID != want {
		return nil, fmt.Errorf("seal: kid %q does not match key material (derived kid %q)", k.KID, want)
	}
	return pub, nil
}

// KeySet is a discovery document: {"keys":[...]}.
type KeySet struct {
	Keys []PublicKey `json:"keys"`
}

// ParseKeySet decodes and validates a discovery document. Duplicate kids
// with different material or status are rejected: ambiguity about which
// key a kid means must fail closed.
func ParseKeySet(data []byte) (KeySet, error) {
	var ks KeySet
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ks); err != nil {
		return KeySet{}, fmt.Errorf("seal: parse key set: %w", err)
	}
	seen := map[string]PublicKey{}
	for _, k := range ks.Keys {
		if _, err := k.Decode(); err != nil {
			return KeySet{}, err
		}
		switch k.Status {
		case "active", "retired", "revoked", "":
		default:
			return KeySet{}, fmt.Errorf("seal: key %s has unknown status %q", k.KID, k.Status)
		}
		if prev, dup := seen[k.KID]; dup && prev != k {
			return KeySet{}, fmt.Errorf("seal: conflicting entries for kid %s", k.KID)
		}
		seen[k.KID] = k
	}
	return ks, nil
}

// LoadKeySetFile reads an operator-supplied public key file
// (SIGAP_NODE_PUBLIC_KEYS_FILE). A missing path is not an error: the
// discovery endpoint then serves only keys recovered from checkpoint
// rows. A present-but-invalid file IS an error — silently serving a
// partial key set would make old checkpoints unverifiable.
func LoadKeySetFile(path string) (KeySet, error) {
	if strings.TrimSpace(path) == "" {
		return KeySet{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return KeySet{}, fmt.Errorf("seal: read public keys file: %w", err)
	}
	return ParseKeySet(data)
}

// Find returns the key with the given kid.
func (ks KeySet) Find(kid string) (PublicKey, bool) {
	for _, k := range ks.Keys {
		if k.KID == kid {
			return k, true
		}
	}
	return PublicKey{}, false
}

// MergeKeySets unions key sets by kid. On conflict the more restrictive
// status wins (revoked > retired > active), so a revocation recorded in
// any source cannot be undone by a stale copy elsewhere.
func MergeKeySets(sets ...KeySet) KeySet {
	rank := map[string]int{"active": 0, "": 0, "retired": 1, "revoked": 2}
	byKID := map[string]PublicKey{}
	for _, ks := range sets {
		for _, k := range ks.Keys {
			if k.Status == "" {
				k.Status = "active"
			}
			if prev, ok := byKID[k.KID]; !ok || rank[k.Status] > rank[prev.Status] {
				byKID[k.KID] = k
			} else if prev.NodeID == "" && k.NodeID != "" {
				prev.NodeID = k.NodeID
				byKID[k.KID] = prev
			}
		}
	}
	out := KeySet{Keys: make([]PublicKey, 0, len(byKID))}
	for _, k := range byKID {
		out.Keys = append(out.Keys, k)
	}
	sort.Slice(out.Keys, func(i, j int) bool { return out.Keys[i].KID < out.Keys[j].KID })
	return out
}

// GenerateKey creates a fresh node key pair. The caller owns storing the
// private key; this package never writes it anywhere except through
// WritePrivateKeyFile, which refuses to overwrite.
func GenerateKey() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	return ed25519.GenerateKey(rand.Reader)
}

// MarshalPrivateKey renders a private key as PKCS#8 PEM. The result is
// secret material: callers must not log or print it.
func MarshalPrivateKey(priv ed25519.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("seal: marshal private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// ParsePrivateKey accepts PKCS#8 PEM (what keygen writes) or a bare
// base64/base64url 32-byte Ed25519 seed (what an operator might inject
// from a secret manager). Error messages never echo the input.
func ParsePrivateKey(data []byte) (ed25519.PrivateKey, error) {
	trimmed := bytes.TrimSpace(data)
	if block, _ := pem.Decode(trimmed); block != nil {
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("seal: private key PEM does not parse as PKCS#8")
		}
		priv, ok := key.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("seal: private key is not Ed25519")
		}
		return priv, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if seed, err := enc.DecodeString(string(trimmed)); err == nil && len(seed) == ed25519.SeedSize {
			return ed25519.NewKeyFromSeed(seed), nil
		}
	}
	return nil, errors.New("seal: private key is neither PKCS#8 PEM nor a base64 Ed25519 seed")
}

// LoadPrivateKeyFromEnv resolves the node private key from the operator's
// configuration: SIGAP_NODE_KEY_FILE (preferred — a mode-0600 file on the
// host) or SIGAP_NODE_PRIVATE_KEY (PEM or base64 seed, for secret-manager
// injection). Exactly one may be set; both set is a configuration error,
// because ambiguity about which key signs checkpoints must fail closed.
// The key material is never included in errors or logs.
func LoadPrivateKeyFromEnv() (ed25519.PrivateKey, error) {
	file := strings.TrimSpace(os.Getenv("SIGAP_NODE_KEY_FILE"))
	inline := strings.TrimSpace(os.Getenv("SIGAP_NODE_PRIVATE_KEY"))
	if file != "" && inline != "" {
		return nil, errors.New("seal: set only one of SIGAP_NODE_KEY_FILE and SIGAP_NODE_PRIVATE_KEY")
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("seal: read node key file: %w", err)
		}
		return ParsePrivateKey(data)
	}
	if inline != "" {
		return ParsePrivateKey([]byte(inline))
	}
	return nil, errors.New("seal: no node key configured (set SIGAP_NODE_KEY_FILE)")
}

// WritePrivateKeyFile writes priv to path with mode 0600, refusing to
// overwrite an existing file: silently replacing a node key would orphan
// every checkpoint the old key signed and look exactly like a compromise.
func WritePrivateKeyFile(path string, priv ed25519.PrivateKey) error {
	pemBytes, err := MarshalPrivateKey(priv)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("seal: create node key file: %w", err)
	}
	if _, err := f.Write(pemBytes); err != nil {
		_ = f.Close()
		return fmt.Errorf("seal: write node key file: %w", err)
	}
	return f.Close()
}

// Checkpoint is one signed statement about the audit chain head. The JSON
// form is the publication form (endpoint, export file): every field a
// third party needs, nothing else. Signature and CheckpointHash are
// derived from CanonicalPayload; they are not part of the signed bytes.
type Checkpoint struct {
	Version            int     `json:"v"`
	Type               string  `json:"type"`
	NodeID             string  `json:"node_id"`
	KID                string  `json:"kid"`
	Alg                string  `json:"alg"`
	HeadSeq            int64   `json:"head_seq"`
	HeadHash           string  `json:"head_hash"`
	LegacyRows         int     `json:"legacy_rows"`
	LegacyStatus       string  `json:"legacy_status"`
	PrevCheckpointHash *string `json:"prev_checkpoint_hash"`
	CreatedAt          string  `json:"created_at"`
	CheckpointHash     string  `json:"checkpoint_hash"`
	Signature          string  `json:"signature"`
}

// canonicalTime matches the audit chain's timestamp rendering: UTC,
// millisecond precision.
func canonicalTime(t time.Time) string {
	return t.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
}

// CanonicalPayload returns the exact bytes the signature covers and
// CheckpointHash digests: a JSON object with keys in fixed order, no
// whitespace, nulls explicit — the same discipline as the v2 audit hash,
// specified for third-party reimplementation in docs/operations/node-seal.md
// and pinned by TestCheckpoint_Vector.
func (c Checkpoint) CanonicalPayload() []byte {
	var b bytes.Buffer
	b.WriteString(`{"v":`)
	b.WriteString(strconv.Itoa(c.Version))
	writeStr := func(name, v string) {
		b.WriteString(`,"`)
		b.WriteString(name)
		b.WriteString(`":`)
		writeJSONString(&b, v)
	}
	writeStr("type", c.Type)
	writeStr("node_id", c.NodeID)
	writeStr("kid", c.KID)
	writeStr("alg", c.Alg)
	b.WriteString(`,"head_seq":`)
	b.WriteString(strconv.FormatInt(c.HeadSeq, 10))
	writeStr("head_hash", c.HeadHash)
	b.WriteString(`,"legacy_rows":`)
	b.WriteString(strconv.Itoa(c.LegacyRows))
	writeStr("legacy_status", c.LegacyStatus)
	b.WriteString(`,"prev_checkpoint_hash":`)
	if c.PrevCheckpointHash == nil {
		b.WriteString("null")
	} else {
		writeJSONString(&b, *c.PrevCheckpointHash)
	}
	writeStr("created_at", c.CreatedAt)
	b.WriteByte('}')
	return b.Bytes()
}

// writeJSONString escapes exactly like the audit chain's canonical JSON:
// only ", \ and control characters; non-ASCII stays raw UTF-8.
func writeJSONString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// ComputeHash returns SHA-256 of the canonical payload, lowercase hex.
// The next checkpoint links to this value as prev_checkpoint_hash, so the
// checkpoint sequence is itself a chain: deleting or reordering a
// published checkpoint breaks the link.
func (c Checkpoint) ComputeHash() string {
	sum := sha256.Sum256(c.CanonicalPayload())
	return hex.EncodeToString(sum[:])
}

// SignCheckpoint builds and signs a checkpoint over a verified chain
// head. headSeq/headHash/legacy* come from audit.VerifyRows' Report; the
// caller must have verified the chain first — sealing an unverified head
// would sign a statement nobody checked.
func SignCheckpoint(priv ed25519.PrivateKey, nodeID string, headSeq int64, headHash string, legacyRows int, legacyStatus string, prevCheckpointHash *string, now time.Time) Checkpoint {
	pub := priv.Public().(ed25519.PublicKey)
	c := Checkpoint{
		Version:            CheckpointVersion,
		Type:               CheckpointType,
		NodeID:             nodeID,
		KID:                KeyID(pub),
		Alg:                Algorithm,
		HeadSeq:            headSeq,
		HeadHash:           headHash,
		LegacyRows:         legacyRows,
		LegacyStatus:       legacyStatus,
		PrevCheckpointHash: prevCheckpointHash,
		CreatedAt:          canonicalTime(now),
	}
	c.CheckpointHash = c.ComputeHash()
	c.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, c.CanonicalPayload()))
	return c
}

// VerifySignature checks the checkpoint's shape, its hash, and its
// signature against the key set. It does NOT check the checkpoint
// against the audit chain — that is VerifyAgainstHead, so a third party
// holding only the checkpoint + keys can still authenticate the
// statement itself. A revoked key rejects the checkpoint outright:
// after a compromise, signatures from that key prove nothing. Retired
// keys verify normally; that is what makes rotation safe.
func (c Checkpoint) VerifySignature(keys KeySet) error {
	if c.Version != CheckpointVersion {
		return fmt.Errorf("checkpoint version %d, want %d", c.Version, CheckpointVersion)
	}
	if c.Type != CheckpointType {
		return fmt.Errorf("checkpoint type %q, want %q", c.Type, CheckpointType)
	}
	if c.Alg != Algorithm {
		return fmt.Errorf("checkpoint alg %q, want %q", c.Alg, Algorithm)
	}
	if c.NodeID == "" {
		return errors.New("checkpoint has no node_id")
	}
	if c.HeadSeq < 1 {
		return fmt.Errorf("checkpoint head_seq %d, want >= 1 (genesis)", c.HeadSeq)
	}
	if !isHex64(c.HeadHash) {
		return errors.New("checkpoint head_hash is not a SHA-256 hex digest")
	}
	if c.PrevCheckpointHash != nil && !isHex64(*c.PrevCheckpointHash) {
		return errors.New("checkpoint prev_checkpoint_hash is not a SHA-256 hex digest")
	}
	if _, err := time.Parse("2006-01-02T15:04:05.000Z", c.CreatedAt); err != nil {
		return fmt.Errorf("checkpoint created_at %q is not canonical UTC milliseconds", c.CreatedAt)
	}
	if got := c.ComputeHash(); got != c.CheckpointHash {
		return fmt.Errorf("checkpoint_hash mismatch: payload digests to %s, document claims %s (a field was modified after signing)", got, c.CheckpointHash)
	}
	key, ok := keys.Find(c.KID)
	if !ok {
		return fmt.Errorf("no published key for kid %s (unknown signer)", c.KID)
	}
	if key.Status == "revoked" {
		return fmt.Errorf("signing key %s is revoked; its checkpoints must not be trusted", c.KID)
	}
	pub, err := key.Decode()
	if err != nil {
		return err
	}
	sig, err := base64.RawURLEncoding.DecodeString(c.Signature)
	if err != nil {
		return fmt.Errorf("checkpoint signature does not decode: %w", err)
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, c.CanonicalPayload(), sig) {
		return errors.New("checkpoint signature does not verify (forged or corrupted checkpoint)")
	}
	return nil
}

// VerifyAgainstHead checks the checkpoint against a verified chain head:
// the head hash at the checkpoint's seq must be exactly what the
// checkpoint signed. headHashAtSeq is supplied by the caller from the
// replayed chain (live table or offline export). A chain that no longer
// contains the checkpoint's seq, or whose hash there differs, was
// rewritten after the checkpoint — that is the alarm Fase 2 exists for.
func (c Checkpoint) VerifyAgainstHead(headHashAtSeq func(seq int64) (string, bool)) error {
	got, ok := headHashAtSeq(c.HeadSeq)
	if !ok {
		return fmt.Errorf("chain has no row at checkpoint head_seq %d (chain truncated after checkpoint)", c.HeadSeq)
	}
	if got != c.HeadHash {
		return fmt.Errorf("head_hash mismatch at seq %d: checkpoint signed %s, chain now has %s (history rewritten after checkpoint)", c.HeadSeq, c.HeadHash, got)
	}
	return nil
}

// VerifyCheckpointChain checks a sequence of checkpoints (oldest first)
// for linkage: each prev_checkpoint_hash must name its predecessor, and
// head_seq must never go backwards. Signatures are checked separately
// via VerifySignature; this catches deleted/reordered checkpoints in a
// published history.
func VerifyCheckpointChain(cps []Checkpoint) error {
	var prev *Checkpoint
	for i := range cps {
		c := &cps[i]
		if prev == nil {
			if c.PrevCheckpointHash != nil {
				return fmt.Errorf("first checkpoint in sequence links to unknown prev_checkpoint_hash %s (earlier checkpoints missing)", *c.PrevCheckpointHash)
			}
		} else {
			if c.PrevCheckpointHash == nil || *c.PrevCheckpointHash != prev.CheckpointHash {
				return fmt.Errorf("checkpoint %s does not link to its predecessor %s (checkpoint deleted or reordered)", c.CheckpointHash, prev.CheckpointHash)
			}
			if c.HeadSeq < prev.HeadSeq {
				return fmt.Errorf("checkpoint head_seq went backwards: %d after %d", c.HeadSeq, prev.HeadSeq)
			}
			if c.NodeID != prev.NodeID {
				return fmt.Errorf("checkpoint node_id changed mid-chain: %q after %q", c.NodeID, prev.NodeID)
			}
		}
		prev = c
	}
	return nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && s == strings.ToLower(s)
}
