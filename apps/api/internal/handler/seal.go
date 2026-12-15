package handler

// Fase 2 public seal surface (docs/operations/node-seal.md): the node
// public keys and the signed audit checkpoints, readable without auth so
// any third party can verify the chain head was sealed by this node and
// not rewritten afterwards. The responses contain only hashes, public
// keys and node metadata — no audit content, no patient data.

import (
	"net/http"
	"os"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/seal"
)

// SealHandler serves GET /.well-known/sigap-keys and
// GET /api/v1/public/audit-checkpoints[/latest].
type SealHandler struct {
	pool *pgxpool.Pool
	// keysFile is SIGAP_NODE_PUBLIC_KEYS_FILE: the operator-published key
	// document (current + retired + revoked keys). Keys recovered from
	// checkpoint rows are merged under it, so rotation history stays
	// verifiable even when the file only lists the current key, and a
	// revocation in the file wins over a stale checkpoint snapshot.
	keysFile string
	nodeID   string
}

// NewSealHandler creates a seal handler. pool may be nil (no database):
// the key endpoint then serves only the operator file, and checkpoints
// answer 503 in plain language rather than inventing data.
func NewSealHandler(pool *pgxpool.Pool) *SealHandler {
	return &SealHandler{
		pool:     pool,
		keysFile: os.Getenv("SIGAP_NODE_PUBLIC_KEYS_FILE"),
		nodeID:   os.Getenv("SIGAP_NODE_ID"),
	}
}

// withKeysFile overrides the operator key file (tests).
func (h *SealHandler) withKeysFile(path string) *SealHandler {
	h.keysFile = path
	return h
}

func (h *SealHandler) keySet(r *http.Request) (seal.KeySet, error) {
	fileKeys, err := seal.LoadKeySetFile(h.keysFile)
	if err != nil {
		return seal.KeySet{}, err
	}
	if h.pool == nil {
		return fileKeys, nil
	}
	cps, err := seal.ListCheckpoints(r.Context(), h.pool, 0)
	if err != nil {
		return seal.KeySet{}, err
	}
	return seal.MergeKeySets(seal.KeysFromCheckpoints(cps), fileKeys), nil
}

// PublicKeys serves the discovery document. An empty key set is a valid
// answer before the operator creates the node key — it says honestly
// that nothing is sealed yet, instead of erroring.
func (h *SealHandler) PublicKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Metode tidak didukung.")
		return
	}
	keys, err := h.keySet(r)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Kunci verifikasi sedang tidak tersedia. Coba lagi nanti.")
		return
	}
	if keys.Keys == nil {
		keys.Keys = []seal.PublicKey{}
	}
	// Public, cacheable briefly: verifiers fetch this on their own
	// schedule; rotation must not be masked by a long cache.
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, keys)
}

// checkpointView is the publication form: the signed checkpoint plus its
// sequence. Exactly the fields a third party needs to verify offline.
type checkpointView struct {
	CheckpointSeq int64 `json:"checkpoint_seq"`
	seal.Checkpoint
}

// PublicCheckpoints serves the checkpoint history, oldest first.
// ?limit=N returns the most recent N (default 30, max 365 — a year of
// daily checkpoints).
func (h *SealHandler) PublicCheckpoints(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Metode tidak didukung.")
		return
	}
	if h.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "Data segel audit sedang tidak tersedia. Coba lagi nanti.")
		return
	}
	limit := 30
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "Parameter limit harus angka positif.")
			return
		}
		limit = n
		if limit > 365 {
			limit = 365
		}
	}
	cps, err := seal.ListCheckpoints(r.Context(), h.pool, limit)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Data segel audit sedang tidak tersedia. Coba lagi nanti.")
		return
	}
	views := make([]checkpointView, 0, len(cps))
	for _, sc := range cps {
		views = append(views, checkpointView{CheckpointSeq: sc.Seq, Checkpoint: sc.Checkpoint})
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    views,
	})
}

// PublicLatestCheckpoint serves only the newest checkpoint, or data:null
// before the first one exists.
func (h *SealHandler) PublicLatestCheckpoint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Metode tidak didukung.")
		return
	}
	if h.pool == nil {
		writeError(w, http.StatusServiceUnavailable, "Data segel audit sedang tidak tersedia. Coba lagi nanti.")
		return
	}
	latest, err := seal.LatestCheckpoint(r.Context(), h.pool)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Data segel audit sedang tidak tersedia. Coba lagi nanti.")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	if latest == nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    checkpointView{CheckpointSeq: latest.Seq, Checkpoint: latest.Checkpoint},
	})
}
