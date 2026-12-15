// Command audit-checkpoint operates the Fase 2 node seal: key generation,
// signed checkpoints over the audit chain head, and offline verification.
//
// Usage:
//
//	audit-checkpoint keygen -out /path/node.key
//	    Create a node key pair. The private key is written mode 0600 and
//	    never printed; stdout carries only the public key document.
//	    Refuses to overwrite an existing file.
//
//	audit-checkpoint create
//	    Verify the audit chain (DATABASE_URL), sign its head with the
//	    node key (SIGAP_NODE_KEY_FILE, SIGAP_NODE_ID), append the
//	    checkpoint, print it as JSON. Idempotent on an unchanged head,
//	    so a daily cron is safe. Refuses a broken chain.
//
//	audit-checkpoint list [-limit N]
//	    Print stored checkpoints as JSONL, oldest first (DATABASE_URL).
//
//	audit-checkpoint keys
//	    Print the discovery key document recovered from stored
//	    checkpoints, merged with SIGAP_NODE_PUBLIC_KEYS_FILE when set.
//
//	audit-checkpoint verify -checkpoints cps.jsonl -keys keys.json [-file audit.jsonl]
//	    Offline: verify checkpoint signatures + linkage, and, when an
//	    audit export is given, that each checkpoint's head hash still
//	    matches the chain at its seq.
//
// Exit codes: 0 ok, 1 verification failed, 2 usage/connection error.
//
// The private key is never printed, logged, or included in any output.
// See docs/operations/node-seal.md for the operator procedure, rotation,
// and the exact claim a checkpoint does and does not make.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/seal"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: audit-checkpoint <keygen|create|list|keys|verify> [flags]")
		return 2
	}
	switch args[0] {
	case "keygen":
		return cmdKeygen(args[1:], stdout, stderr)
	case "create":
		return cmdCreate(args[1:], stdout, stderr)
	case "list":
		return cmdList(args[1:], stdout, stderr)
	case "keys":
		return cmdKeys(args[1:], stdout, stderr)
	case "verify":
		return cmdVerify(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "audit-checkpoint: unknown command %q\n", args[0])
		return 2
	}
}

func cmdKeygen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "path for the new private key file (mode 0600, must not exist)")
	nodeID := fs.String("node-id", os.Getenv("SIGAP_NODE_ID"), "node id recorded in the public key document")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *out == "" {
		fmt.Fprintln(stderr, "audit-checkpoint keygen: -out is required")
		return 2
	}
	pub, priv, err := seal.GenerateKey()
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint keygen: %v\n", err)
		return 2
	}
	if err := seal.WritePrivateKeyFile(*out, priv); err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint keygen: %v\n", err)
		return 2
	}
	// Only the public half is printed. The private key exists solely in
	// the file just written.
	doc, _ := json.MarshalIndent(seal.KeySet{
		Keys: []seal.PublicKey{seal.NewPublicKey(pub, "active", *nodeID)},
	}, "", "  ")
	fmt.Fprintln(stdout, string(doc))
	fmt.Fprintf(stderr, "node key written to %s (mode 0600); kid %s\n", *out, seal.KeyID(pub))
	return 0
}

func connect(ctx context.Context, stderr io.Writer) (*pgxpool.Pool, int) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = os.Getenv("SIGAP_DATABASE_URL")
	}
	if dbURL == "" {
		fmt.Fprintln(stderr, "audit-checkpoint: DATABASE_URL is required")
		return nil, 2
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint: connect: %v\n", err)
		return nil, 2
	}
	return pool, 0
}

func cmdCreate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nodeID := fs.String("node-id", os.Getenv("SIGAP_NODE_ID"), "node id sealed into the checkpoint")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	priv, err := seal.LoadPrivateKeyFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint create: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, code := connect(ctx, stderr)
	if pool == nil {
		return code
	}
	defer pool.Close()

	stored, created, err := seal.CreateCheckpoint(ctx, pool, priv, *nodeID, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint create: %v\n", err)
		return 1
	}
	out, _ := json.Marshal(stored.Checkpoint)
	fmt.Fprintln(stdout, string(out))
	if created {
		fmt.Fprintf(stderr, "checkpoint %d created: head_seq %d kid %s\n",
			stored.Seq, stored.Checkpoint.HeadSeq, stored.Checkpoint.KID)
	} else {
		fmt.Fprintf(stderr, "head unchanged; checkpoint %d already seals head_seq %d\n",
			stored.Seq, stored.Checkpoint.HeadSeq)
	}
	return 0
}

func cmdList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	limit := fs.Int("limit", 0, "most recent N checkpoints (0 = all)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, code := connect(ctx, stderr)
	if pool == nil {
		return code
	}
	defer pool.Close()
	cps, err := seal.ListCheckpoints(ctx, pool, *limit)
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint list: %v\n", err)
		return 2
	}
	enc := json.NewEncoder(stdout)
	for _, sc := range cps {
		if err := enc.Encode(sc.Checkpoint); err != nil {
			fmt.Fprintf(stderr, "audit-checkpoint list: %v\n", err)
			return 2
		}
	}
	return 0
}

func cmdKeys(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("keys", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, code := connect(ctx, stderr)
	if pool == nil {
		return code
	}
	defer pool.Close()
	cps, err := seal.ListCheckpoints(ctx, pool, 0)
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint keys: %v\n", err)
		return 2
	}
	fileKeys, err := seal.LoadKeySetFile(os.Getenv("SIGAP_NODE_PUBLIC_KEYS_FILE"))
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint keys: %v\n", err)
		return 2
	}
	merged := seal.MergeKeySets(seal.KeysFromCheckpoints(cps), fileKeys)
	if merged.Keys == nil {
		merged.Keys = []seal.PublicKey{}
	}
	out, _ := json.MarshalIndent(merged, "", "  ")
	fmt.Fprintln(stdout, string(out))
	return 0
}

func cmdVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cpsFile := fs.String("checkpoints", "", "checkpoint JSONL file (from list or the public endpoint)")
	keysFile := fs.String("keys", "", "public key document (from keys or /.well-known/sigap-keys)")
	auditFile := fs.String("file", "", "optional audit JSONL export to check heads against")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cpsFile == "" || *keysFile == "" {
		fmt.Fprintln(stderr, "audit-checkpoint verify: -checkpoints and -keys are required")
		return 2
	}
	cps, err := loadCheckpoints(*cpsFile)
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint verify: %v\n", err)
		return 2
	}
	keysData, err := os.ReadFile(*keysFile)
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint verify: %v\n", err)
		return 2
	}
	keys, err := seal.ParseKeySet(keysData)
	if err != nil {
		fmt.Fprintf(stderr, "audit-checkpoint verify: %v\n", err)
		return 2
	}
	if code := verifyCheckpoints(cps, keys, stdout); code != 0 {
		return code
	}
	if *auditFile != "" {
		rows, err := loadAuditExport(*auditFile)
		if err != nil {
			fmt.Fprintf(stderr, "audit-checkpoint verify: %v\n", err)
			return 2
		}
		rep := audit.VerifyRows(rows)
		if !rep.OK {
			fmt.Fprintf(stdout, "BROKEN: audit chain does not verify: %s\n", rep.Reason)
			return 1
		}
		bySeq := map[int64]string{}
		for _, r := range rows {
			if r.HashVersion == 2 && r.EventHash != nil {
				bySeq[r.Seq] = *r.EventHash
			}
		}
		for _, cp := range cps {
			if err := cp.VerifyAgainstHead(func(seq int64) (string, bool) {
				h, ok := bySeq[seq]
				return h, ok
			}); err != nil {
				fmt.Fprintf(stdout, "BROKEN: %v\n", err)
				return 1
			}
		}
		fmt.Fprintf(stdout, "OK: %d checkpoint(s) verified against chain head seq %d\n", len(cps), rep.HeadSeq)
		return 0
	}
	fmt.Fprintf(stdout, "OK: %d checkpoint(s) signature- and linkage-verified (no chain export given)\n", len(cps))
	return 0
}

// verifyCheckpoints checks signatures and linkage, printing the first
// failure. Shared shape with audit-verify's -checkpoints mode.
func verifyCheckpoints(cps []seal.Checkpoint, keys seal.KeySet, stdout io.Writer) int {
	if len(cps) == 0 {
		fmt.Fprintln(stdout, "BROKEN: no checkpoints in file")
		return 1
	}
	for _, cp := range cps {
		if err := cp.VerifySignature(keys); err != nil {
			fmt.Fprintf(stdout, "BROKEN: checkpoint head_seq %d: %v\n", cp.HeadSeq, err)
			return 1
		}
	}
	if err := seal.VerifyCheckpointChain(cps); err != nil {
		fmt.Fprintf(stdout, "BROKEN: %v\n", err)
		return 1
	}
	return 0
}

func loadCheckpoints(path string) ([]seal.Checkpoint, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []seal.Checkpoint
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var cp seal.Checkpoint
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cp); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		out = append(out, cp)
	}
	return out, sc.Err()
}

// loadAuditExport reads the JSONL form cmd/audit-verify -export writes.
// Duplicated in miniature rather than imported: the two commands are
// separate binaries and the export format is the contract between them.
func loadAuditExport(path string) ([]audit.Row, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []audit.Row
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var e struct {
			ID            string          `json:"id"`
			Seq           *int64          `json:"seq"`
			HashVersion   int             `json:"hash_version"`
			OccurredAt    time.Time       `json:"occurred_at"`
			CreatedAt     time.Time       `json:"created_at"`
			ActorUserID   *string         `json:"actor_user_id"`
			ActorType     string          `json:"actor_type"`
			ActorLabel    *string         `json:"actor_label"`
			Action        string          `json:"action"`
			ResourceType  string          `json:"resource_type"`
			ResourceID    *string         `json:"resource_id"`
			FacilityID    *string         `json:"facility_id"`
			FacilityLabel *string         `json:"facility_label"`
			RequestID     *string         `json:"request_id"`
			IPHash        *string         `json:"ip_hash"`
			UserAgentHash *string         `json:"user_agent_hash"`
			Metadata      json.RawMessage `json:"metadata"`
			PreviousHash  *string         `json:"previous_hash"`
			EventHash     *string         `json:"event_hash"`
		}
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		r := audit.Row{
			ID: e.ID, HashVersion: e.HashVersion,
			OccurredAt: e.OccurredAt, CreatedAt: e.CreatedAt,
			ActorUserID: e.ActorUserID, ActorType: e.ActorType, ActorLabel: e.ActorLabel,
			Action: e.Action, ResourceType: e.ResourceType, ResourceID: e.ResourceID,
			FacilityID: e.FacilityID, FacilityLabel: e.FacilityLabel, RequestID: e.RequestID,
			IPHash: e.IPHash, UserAgentHash: e.UserAgentHash,
			PreviousHash: e.PreviousHash, EventHash: e.EventHash,
			Metadata: map[string]any{},
		}
		if e.Seq != nil {
			r.Seq = *e.Seq
		}
		if len(e.Metadata) > 0 {
			dec := json.NewDecoder(bytes.NewReader(e.Metadata))
			dec.UseNumber()
			if err := dec.Decode(&r.Metadata); err != nil {
				return nil, fmt.Errorf("line %d metadata: %w", line, err)
			}
		}
		out = append(out, r)
	}
	return out, sc.Err()
}
