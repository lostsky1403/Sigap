// Command audit-verify replays the audit hash chain (v2, migration 0022)
// and reports the first broken row, if any.
//
// Usage:
//
//	audit-verify                 verify the live table (DATABASE_URL)
//	audit-verify -export         write the table as JSONL to stdout
//	audit-verify -file dump.jsonl  verify an export offline, no database
//
// Exit codes: 0 chain verified, 1 chain broken (reason on stdout),
// 2 usage/connection error. Schedule the live mode (e.g. daily cron) and
// alert on exit 1; keep the printed head_seq/head_hash somewhere the
// database operator cannot rewrite — that copy is what turns "internally
// consistent" into evidence (see docs/operations/audit-chain.md).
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
)

// exportRow is the JSONL wire form of one audit_events row: every stored
// column, so an offline verifier needs nothing from the server.
type exportRow struct {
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

func toExport(r audit.Row) exportRow {
	e := exportRow{
		ID: r.ID, HashVersion: r.HashVersion,
		OccurredAt: r.OccurredAt, CreatedAt: r.CreatedAt,
		ActorUserID: r.ActorUserID, ActorType: r.ActorType, ActorLabel: r.ActorLabel,
		Action: r.Action, ResourceType: r.ResourceType, ResourceID: r.ResourceID,
		FacilityID: r.FacilityID, FacilityLabel: r.FacilityLabel, RequestID: r.RequestID,
		IPHash: r.IPHash, UserAgentHash: r.UserAgentHash,
		PreviousHash: r.PreviousHash, EventHash: r.EventHash,
	}
	if r.Seq != 0 {
		seq := r.Seq
		e.Seq = &seq
	}
	meta, _ := json.Marshal(r.Metadata)
	e.Metadata = meta
	return e
}

func fromExport(e exportRow) (audit.Row, error) {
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
			return r, fmt.Errorf("row %s metadata: %w", e.ID, err)
		}
	}
	return r, nil
}

func loadExport(rd io.Reader) ([]audit.Row, error) {
	var rows []audit.Row
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var e exportRow
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		row, err := fromExport(e)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		rows = append(rows, row)
	}
	return rows, sc.Err()
}

func printReport(rep audit.Report) int {
	out, _ := json.Marshal(rep)
	fmt.Println(string(out))
	if rep.OK {
		fmt.Printf("OK: v2 chain verified, head seq %d hash %s; legacy segment %d rows (%s)\n",
			rep.HeadSeq, rep.HeadHash, rep.LegacyRows, rep.LegacyStatus)
		return 0
	}
	fmt.Printf("BROKEN: %s\n", rep.Reason)
	return 1
}

func run() int {
	export := flag.Bool("export", false, "write audit_events as JSONL to stdout (needs DATABASE_URL)")
	file := flag.String("file", "", "verify a JSONL export offline instead of the live table")
	flag.Parse()

	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "audit-verify: %v\n", err)
			return 2
		}
		defer f.Close()
		rows, err := loadExport(f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "audit-verify: %v\n", err)
			return 2
		}
		return printReport(audit.VerifyRows(rows))
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		fmt.Fprintln(os.Stderr, "audit-verify: DATABASE_URL is required (or use -file)")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "audit-verify: connect: %v\n", err)
		return 2
	}
	defer pool.Close()

	if *export {
		rows, err := audit.LoadRows(ctx, pool)
		if err != nil {
			fmt.Fprintf(os.Stderr, "audit-verify: %v\n", err)
			return 2
		}
		enc := json.NewEncoder(os.Stdout)
		for _, r := range rows {
			if err := enc.Encode(toExport(r)); err != nil {
				fmt.Fprintf(os.Stderr, "audit-verify: export: %v\n", err)
				return 2
			}
		}
		return 0
	}

	rep, err := audit.VerifyChain(ctx, pool)
	if err != nil {
		fmt.Fprintf(os.Stderr, "audit-verify: %v\n", err)
		return 2
	}
	return printReport(rep)
}

func main() { os.Exit(run()) }
