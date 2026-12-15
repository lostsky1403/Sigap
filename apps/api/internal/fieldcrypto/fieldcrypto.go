// Package fieldcrypto implements Fase 3 slice 1 of the decentralisation
// design (docs/operations/field-encryption.md): field-level encryption
// for patient-identifying columns, plus keyed blind indexes so equality
// lookup and uniqueness survive encryption.
//
// Design, in one paragraph: each facility/instance holds one active
// 32-byte master key in a mode-0600 file OUTSIDE the database (the same
// posture as the Fase 2 node seal key), plus zero or more retired keys
// that may only decrypt. From a master key three independent subkeys are
// derived with HMAC-SHA256 domain labels — encryption, blind index, and
// key id — so the blind-index key is never the encryption key and the
// kid reveals nothing about either. Values are AES-256-GCM sealed with
// the table+column as additional authenticated data, so a ciphertext
// copied into another column does not decrypt. A blind index is an
// HMAC over a domain label and the normalised value: equality lookup
// without plaintext, and without the plain-SHA-256 dictionary attack a
// small phone-number space invites.
//
// Fail-closed is the contract: a missing key, a wrong key, an unknown
// kid, or a malformed envelope is an error, never a plaintext fallback
// and never a silently corrupted value. Key material is never stored in
// the database, never logged, and never included in an error.
package fieldcrypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// EnvelopePrefix versions the ciphertext format. The full stored form is
//
//	sigap-fc1.<kid>.<base64url(nonce || ciphertext || GCM tag)>
//
// where nonce is 12 random bytes, the cipher is AES-256-GCM under the
// encryption subkey of the key named by kid, and the additional
// authenticated data is "sigap.fieldcrypto.v1|<table>|<column>".
// Byte-exact specification: docs/operations/field-encryption.md.
const EnvelopePrefix = "sigap-fc1"

// BlindPrefix versions the blind-index format:
//
//	v1:<kid>:<hex HMAC-SHA256>
//
// The HMAC runs under the blind subkey of the key named by kid, over
// "sigap.blind.v1|<domain>|<normalised value>". Carrying the kid lets a
// lookup compute candidates under every key in the ring, so search keeps
// working across a rotation before the reindex step rewrites indexes
// under the active key.
const BlindPrefix = "v1"

// Blind domains. A domain separates index spaces so the same value in
// two roles never produces the same index.
const (
	DomainPhone   = "phone"
	DomainCheckin = "checkin_code"
)

// MasterKeySize is the required master key length: 32 bytes.
const MasterKeySize = 32

// keyFileHeader is the first line of a key file; the second line is the
// base64 (standard encoding) 32-byte master key. The header exists so a
// wrong file (a node-seal PEM, a checkpoint export) fails with a clear
// message instead of a confusing decode error.
const keyFileHeader = "SIGAP-FIELD-KEY-V1"

// Environment variables, mirroring the node-seal pattern: file paths,
// never key material in the environment itself.
const (
	EnvKeyFile         = "SIGAP_FIELD_KEY_FILE"
	EnvRetiredKeyFiles = "SIGAP_FIELD_RETIRED_KEY_FILES"
)

// ErrNoKey means no field-encryption key is configured. Callers must
// fail the operation, not fall back to plaintext.
var ErrNoKey = errors.New("fieldcrypto: no field key configured (set SIGAP_FIELD_KEY_FILE)")

// key is one generation of master key material, reduced to its derived
// subkeys. The master itself is not retained.
type key struct {
	kid       string
	encKey    []byte
	blindKey  []byte
	notifyKey []byte
}

func derive(master []byte, label string) []byte {
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte(label))
	return mac.Sum(nil)
}

func newKey(master []byte) (*key, error) {
	if len(master) != MasterKeySize {
		return nil, fmt.Errorf("fieldcrypto: master key is %d bytes, want %d", len(master), MasterKeySize)
	}
	kidSum := derive(master, "sigap.fieldcrypto.kid.v1")
	return &key{
		kid:       hex.EncodeToString(kidSum)[:32],
		encKey:    derive(master, "sigap.fieldcrypto.enc.v1"),
		blindKey:  derive(master, "sigap.fieldcrypto.blind.v1"),
		notifyKey: derive(master, "sigap.fieldcrypto.notify.v1"),
	}, nil
}

// Keyring is the set of keys a process may use: exactly one active key
// (encrypts and decrypts, produces new blind indexes) plus any number
// of retired keys (decrypt and blind-candidate generation only). That
// asymmetry is what makes rotation safe: after rotating A→B, old rows
// still decrypt under A, new rows are sealed under B, and phone/check-in
// lookup finds both until the operator reindexes.
type Keyring struct {
	active  *key
	retired []*key
	byKID   map[string]*key
}

// NewKeyring builds a ring from raw master keys. It exists for tests and
// for the operator CLI; the API loads from files via LoadFromEnv.
func NewKeyring(activeMaster []byte, retiredMasters ...[]byte) (*Keyring, error) {
	active, err := newKey(activeMaster)
	if err != nil {
		return nil, err
	}
	ring := &Keyring{active: active, byKID: map[string]*key{active.kid: active}}
	for _, master := range retiredMasters {
		k, err := newKey(master)
		if err != nil {
			return nil, err
		}
		if _, dup := ring.byKID[k.kid]; dup {
			return nil, fmt.Errorf("fieldcrypto: duplicate key kid %s in ring (same key listed twice)", k.kid)
		}
		ring.retired = append(ring.retired, k)
		ring.byKID[k.kid] = k
	}
	return ring, nil
}

// ActiveKID names the key new ciphertexts and blind indexes carry.
func (r *Keyring) ActiveKID() string { return r.active.kid }

// KIDs lists every kid in the ring, active first. Kids are safe to log:
// they are HMAC outputs under a domain label, not key material.
func (r *Keyring) KIDs() []string {
	out := []string{r.active.kid}
	for _, k := range r.retired {
		out = append(out, k.kid)
	}
	return out
}

func aad(table, column string) []byte {
	return []byte("sigap.fieldcrypto.v1|" + table + "|" + column)
}

// Encrypt seals plaintext for one table column under the active key.
func (r *Keyring) Encrypt(table, column, plaintext string) (string, error) {
	return r.active.encrypt(table, column, plaintext, nil)
}

// encrypt seals with an explicit nonce when nonce is non-nil. The nonce
// parameter exists only so the test vector can pin the envelope
// byte-for-byte; production callers always pass nil (random nonce).
func (k *key) encrypt(table, column, plaintext string, nonce []byte) (string, error) {
	block, err := aes.NewCipher(k.encKey)
	if err != nil {
		return "", fmt.Errorf("fieldcrypto: cipher init: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("fieldcrypto: gcm init: %w", err)
	}
	if nonce == nil {
		nonce = make([]byte, gcm.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return "", fmt.Errorf("fieldcrypto: nonce: %w", err)
		}
	}
	sealed := gcm.Seal(nil, nonce, []byte(plaintext), aad(table, column))
	payload := make([]byte, 0, len(nonce)+len(sealed))
	payload = append(payload, nonce...)
	payload = append(payload, sealed...)
	return EnvelopePrefix + "." + k.kid + "." + base64.RawURLEncoding.EncodeToString(payload), nil
}

// Decrypt opens an envelope produced by Encrypt for the same table
// column. Any deviation — unknown kid, malformed envelope, wrong
// column, tampered bytes — is an error. There is deliberately no
// plaintext fallback path anywhere in this package.
func (r *Keyring) Decrypt(table, column, envelope string) (string, error) {
	parts := strings.Split(envelope, ".")
	if len(parts) != 3 || parts[0] != EnvelopePrefix {
		return "", fmt.Errorf("fieldcrypto: malformed envelope for %s.%s (want %s.<kid>.<payload>)", table, column, EnvelopePrefix)
	}
	k, ok := r.byKID[parts[1]]
	if !ok {
		return "", fmt.Errorf("fieldcrypto: no key in ring for kid %s (%s.%s); the key that sealed this value is missing — refusing to guess", parts[1], table, column)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", fmt.Errorf("fieldcrypto: envelope payload for %s.%s does not decode", table, column)
	}
	block, err := aes.NewCipher(k.encKey)
	if err != nil {
		return "", fmt.Errorf("fieldcrypto: cipher init: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("fieldcrypto: gcm init: %w", err)
	}
	if len(payload) < gcm.NonceSize()+gcm.Overhead() {
		return "", fmt.Errorf("fieldcrypto: envelope payload for %s.%s is too short (%d bytes)", table, column, len(payload))
	}
	plain, err := gcm.Open(nil, payload[:gcm.NonceSize()], payload[gcm.NonceSize():], aad(table, column))
	if err != nil {
		return "", fmt.Errorf("fieldcrypto: cannot decrypt %s.%s (wrong key, wrong column, or tampered ciphertext)", table, column)
	}
	return string(plain), nil
}

// Blind returns the blind index of a normalised value under the active
// key. Normalisation is the caller's job and is part of the contract:
// phones arrive in canonical +62 form (normalizePhone), check-in codes
// folded via FoldCheckinCode.
func (r *Keyring) Blind(domain, normalised string) string {
	return r.active.blind(domain, normalised)
}

// BlindCandidates returns the blind index of a normalised value under
// EVERY key in the ring, active first. Lookup queries match
// `blind_column = ANY(candidates)` so rows sealed before a rotation are
// still found before the reindex step runs.
func (r *Keyring) BlindCandidates(domain, normalised string) []string {
	out := []string{r.active.blind(domain, normalised)}
	for _, k := range r.retired {
		out = append(out, k.blind(domain, normalised))
	}
	return out
}

func (k *key) blind(domain, normalised string) string {
	mac := hmac.New(sha256.New, k.blindKey)
	mac.Write([]byte("sigap.blind.v1|" + domain + "|" + normalised))
	return BlindPrefix + ":" + k.kid + ":" + hex.EncodeToString(mac.Sum(nil))
}

// ContactHash returns the keyed hash stored in
// notification_outbox.recipient_contact_hash (Fase 3 slice 2) plus the
// kid of the key that produced it. It replaces the plain SHA-256 of the
// normalised contact, which anyone holding a dump could dictionary-
// attack over the small Indonesian phone-number space. The hash runs
// under a dedicated notify subkey — never the encryption or blind
// subkey — over a domain-labelled normalised value, so a contact hash
// can never be confused with a blind index of the same number.
// Normalisation is the caller's job (notification.normaliseForHash) and
// is part of the contract, exactly as for Blind.
func (r *Keyring) ContactHash(normalised string) (hash []byte, kid string) {
	mac := hmac.New(sha256.New, r.active.notifyKey)
	mac.Write([]byte("sigap.notify.v1|" + normalised))
	return mac.Sum(nil), r.active.kid
}

// FoldCheckinCode canonicalises a check-in code for blind indexing:
// upper-case, with the confusable digits folded to letters (0→O, 1→I),
// exactly the translate() fold the pre-encryption lookup used. Two
// codes that differ only by a confusable pair share a blind index; the
// caller decrypts the candidates and applies exact-then-folded
// resolution, so ambiguity still fails closed.
func FoldCheckinCode(code string) string {
	upper := strings.ToUpper(strings.TrimSpace(code))
	r := strings.NewReplacer("0", "O", "1", "I")
	return r.Replace(upper)
}

// GenerateMasterKey creates a fresh 32-byte master key. The caller owns
// storing it (WriteKeyFile); this package never prints key material.
func GenerateMasterKey() ([]byte, error) {
	master := make([]byte, MasterKeySize)
	if _, err := rand.Read(master); err != nil {
		return nil, fmt.Errorf("fieldcrypto: generate key: %w", err)
	}
	return master, nil
}

// KIDForMaster derives the kid a master key will carry, so keygen can
// report it without building a ring.
func KIDForMaster(master []byte) (string, error) {
	k, err := newKey(master)
	if err != nil {
		return "", err
	}
	return k.kid, nil
}

// MarshalKeyFile renders a master key in key-file form. The result is
// secret material: callers must not log or print it.
func MarshalKeyFile(master []byte) ([]byte, error) {
	if len(master) != MasterKeySize {
		return nil, fmt.Errorf("fieldcrypto: master key is %d bytes, want %d", len(master), MasterKeySize)
	}
	return []byte(keyFileHeader + "\n" + base64.StdEncoding.EncodeToString(master) + "\n"), nil
}

// ParseKeyFile decodes key-file form. Error messages never echo input.
func ParseKeyFile(data []byte) ([]byte, error) {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || strings.TrimSpace(lines[0]) != keyFileHeader {
		return nil, errors.New("fieldcrypto: key file does not start with " + keyFileHeader)
	}
	master, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil {
		return nil, errors.New("fieldcrypto: key file body is not base64")
	}
	if len(master) != MasterKeySize {
		return nil, fmt.Errorf("fieldcrypto: key file holds %d bytes, want %d", len(master), MasterKeySize)
	}
	return master, nil
}

// WriteKeyFile writes master to path with mode 0600, refusing to
// overwrite an existing file: silently replacing a field key would make
// every value it sealed permanently unreadable and look exactly like a
// compromise (same rule as the node-seal keygen).
func WriteKeyFile(path string, master []byte) error {
	body, err := MarshalKeyFile(master)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("fieldcrypto: create key file: %w", err)
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return fmt.Errorf("fieldcrypto: write key file: %w", err)
	}
	return f.Close()
}

// LoadKeyFile reads one key file. A file readable by group or others is
// refused: a field key that any local account can read protects
// nothing, and failing loudly at startup beats discovering it after a
// leak. (Bind-mounted secret files must be chmod 600 on the host.)
func LoadKeyFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("fieldcrypto: stat key file: %w", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("fieldcrypto: key file %s has mode %04o; want 0600 (chmod 600 %s)", path, perm, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("fieldcrypto: read key file: %w", err)
	}
	return ParseKeyFile(data)
}

// LoadFromEnv builds the ring from SIGAP_FIELD_KEY_FILE (active) and
// SIGAP_FIELD_RETIRED_KEY_FILES (comma-separated decrypt-only files).
// No active file configured is ErrNoKey — callers fail closed.
func LoadFromEnv() (*Keyring, error) {
	activePath := strings.TrimSpace(os.Getenv(EnvKeyFile))
	if activePath == "" {
		return nil, ErrNoKey
	}
	active, err := LoadKeyFile(activePath)
	if err != nil {
		return nil, err
	}
	var retired [][]byte
	for _, p := range strings.Split(os.Getenv(EnvRetiredKeyFiles), ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		master, err := LoadKeyFile(p)
		if err != nil {
			return nil, err
		}
		retired = append(retired, master)
	}
	return NewKeyring(active, retired...)
}

var (
	envCacheMu  sync.Mutex
	envCacheKey string
	envCache    *Keyring
	envCacheErr error
)

// FromEnv is LoadFromEnv with caching keyed by the environment values,
// so handlers can resolve the ring per request without re-reading key
// files, while a changed environment (rotation + restart, or a test
// pointing at a fresh key) is picked up. Errors are cached under the
// same key: a broken configuration fails every request the same way
// until the operator fixes it, never intermittently.
func FromEnv() (*Keyring, error) {
	sig := os.Getenv(EnvKeyFile) + "\x00" + os.Getenv(EnvRetiredKeyFiles)
	envCacheMu.Lock()
	defer envCacheMu.Unlock()
	if sig == envCacheKey && (envCache != nil || envCacheErr != nil) {
		return envCache, envCacheErr
	}
	ring, err := LoadFromEnv()
	envCacheKey, envCache, envCacheErr = sig, ring, err
	return ring, err
}
