// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build linux || darwin

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"time"

	native "github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/relay/protocol"
)

const executionSchemaVersion = 4

// This node contract is shared through authenticated control JSON, not through
// an import from Discovery. TokenDigest binds the complete signed permit.
type managedAdmission struct {
	RenewOnly    bool   `json:"renew_only,omitempty"`
	Schema       int    `json:"schema_version"`
	ID           string `json:"admission_id"`
	Command      uint64 `json:"command_sequence"`
	Node         string `json:"node_id"`
	Instance     string `json:"instance"`
	Assignment   string `json:"assignment_id"`
	Kind         string `json:"kind"`
	Subject      string `json:"subject"`
	Target       string `json:"target,omitempty"`
	Credential   string `json:"credential_id"`
	TokenDigest  string `json:"token_digest"`
	Slots        uint64 `json:"slots"`
	ExpiresAt    int64  `json:"expires_at"`
	Legacy       bool   `json:"legacy_ambiguous"`
	Native       string `json:"native_subject,omitempty"`
	NativeTarget string `json:"native_target,omitempty"`
	Purpose      string `json:"purpose,omitempty"`
}
type managedResource struct {
	ID       string `json:"assignment_id"`
	Command  uint64 `json:"command_sequence"`
	Sequence uint64 `json:"resource_sequence"`
	Active   uint64 `json:"active"`
	Reserved uint64 `json:"reserved"`
	Retired  uint64 `json:"retired"`
}

func (a managedAdmission) valid() bool {
	if a.Schema != 1 || a.Kind != "native" || !managedName.MatchString(a.ID) || !managedName.MatchString(a.Node) || !managedName.MatchString(a.Instance) || !managedName.MatchString(a.Assignment) || !managedName.MatchString(a.Credential) || len(a.Subject) != 64 || len(a.TokenDigest) != 64 || a.Slots != 1 || a.ExpiresAt <= 0 || a.Command > 1<<53-1 {
		return false
	}
	device, err := native.DeviceIDFromString(a.Native)
	if err != nil || device.String() != a.Native {
		return false
	}
	if a.Purpose == "join" {
		return a.NativeTarget == "" && a.Target == "" && a.Command == 0
	}
	target, err := native.DeviceIDFromString(a.NativeTarget)
	return !a.RenewOnly && a.Purpose == "connect" && a.Command > 0 && len(a.Target) == 64 && a.Subject != a.Target && err == nil && target.String() == a.NativeTarget && a.Native != a.NativeTarget
}

func openManagedExecution(path, node, instance string) (*managedExecution, error) {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", "rw")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "fullfsync(ON)")
	q.Add("_pragma", "busy_timeout(1000)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	m := &managedExecution{periodNow: time.Now, db: db, path: path, node: node, instance: instance, changed: make(chan struct{}), sessions: map[string]executionBucket{}, sampleAt: time.Now(), lastWall: time.Now().Unix()}
	var recovery *sql.Tx
	fail := func(err error) (*managedExecution, error) {
		// Startup must retain the volume lock until its database worker stops.
		if m.commitPending != nil {
			<-m.commitPending.done
		}
		if recovery != nil {
			_ = recovery.Rollback()
		}
		_ = db.Close()
		return nil, err
	}
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fail(err)
	}
	if version == 1 {
		_, err = db.Exec(`BEGIN IMMEDIATE;
 CREATE TABLE execution_meta(id INTEGER PRIMARY KEY CHECK(id=1),admissions INTEGER,budgets INTEGER,streams INTEGER,totals INTEGER,blocks INTEGER);
 INSERT INTO execution_meta VALUES(1,0,0,0,0,0);
 CREATE TABLE execution_admissions(id TEXT PRIMARY KEY,command INTEGER,instance TEXT,purpose TEXT,body BLOB,digest TEXT,active INTEGER,retired INTEGER,sequence INTEGER);
 CREATE UNIQUE INDEX execution_commands ON execution_admissions(instance,command) WHERE purpose='connect';
 CREATE UNIQUE INDEX execution_tokens ON execution_admissions(instance,json_extract(body,'$.token_digest'));
 CREATE TABLE execution_budgets(instance TEXT,period TEXT,approved INTEGER,spent INTEGER,revision INTEGER,start INTEGER,end INTEGER,PRIMARY KEY(instance,period));
 CREATE TABLE execution_blocks(id INTEGER PRIMARY KEY AUTOINCREMENT,instance TEXT,period TEXT,reserved INTEGER);
 CREATE TABLE execution_streams(instance TEXT PRIMARY KEY,issued INTEGER,ack INTEGER,archived INTEGER);
 CREATE TABLE execution_records(instance TEXT,seq INTEGER,body BLOB,digest TEXT,acked_at INTEGER,PRIMARY KEY(instance,seq));
 CREATE TABLE execution_totals(instance TEXT,period TEXT,resource TEXT,direction TEXT,body BLOB,digest TEXT,dirty INTEGER,PRIMARY KEY(instance,period,resource,direction));
 PRAGMA user_version=2; COMMIT;`)
		if err != nil {
			return fail(err)
		}
	} else if version < 2 || version > executionSchemaVersion {
		return fail(errExecutionSealed)
	}
	if version < 3 {
		tx, err := db.Begin()
		if err != nil {
			return fail(err)
		}
		recovery = tx
		if _, err = tx.Exec(`ALTER TABLE execution_budgets ADD COLUMN digest TEXT NOT NULL DEFAULT ''; CREATE UNIQUE INDEX IF NOT EXISTS execution_tokens ON execution_admissions(instance,json_extract(body,'$.token_digest'));`); err != nil {
			return fail(err)
		}
		rows, err := tx.Query(`SELECT instance,period FROM execution_budgets`)
		if err != nil {
			return fail(err)
		}
		var keys [][2]string
		for rows.Next() {
			var k [2]string
			if err = rows.Scan(&k[0], &k[1]); err != nil {
				rows.Close() //nolint:sqlclosecheck // Release the single SQLite connection before the caller handles the error.
				return fail(err)
			}
			keys = append(keys, k)
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return fail(err)
		}
		for _, k := range keys {
			if err = m.sealBudget(tx, k[0], k[1]); err != nil {
				return fail(err)
			}
		}
		if _, err = tx.Exec(`PRAGMA user_version=3`); err != nil {
			return fail(err)
		}
		if err = tx.Commit(); err != nil {
			return fail(err)
		}
	}
	if version < 4 {
		tx, err := db.Begin()
		if err != nil {
			return fail(err)
		}
		recovery = tx
		if _, err = tx.Exec(`ALTER TABLE execution_meta ADD COLUMN unacked_bytes INTEGER NOT NULL DEFAULT 0 CHECK(unacked_bytes>=0);
 UPDATE execution_meta SET unacked_bytes=(SELECT coalesce(sum(length(r.body)+128),0) FROM execution_records r JOIN execution_streams s USING(instance) WHERE r.seq>s.ack);
 PRAGMA user_version=4`); err != nil {
			return fail(err)
		}
		if err = tx.Commit(); err != nil {
			return fail(err)
		}
	}
	if err = m.validate(); err != nil {
		return fail(err)
	}
	tx, err := db.Begin()
	if err != nil {
		return fail(err)
	}
	recovery = tx
	defer m.rollback(tx)
	rows, err := tx.Query(`SELECT id,instance,period,reserved FROM execution_blocks ORDER BY id`)
	if err != nil {
		return fail(err)
	}
	var tails []managedMeter
	for rows.Next() {
		var id int64
		var r managedMeter
		if rows.Scan(&id, &r.Instance, &r.Period, &r.Unknown) != nil {
			rows.Close() //nolint:sqlclosecheck // Release the single SQLite connection before the caller handles the error.
			return fail(errExecutionSealed)
		}
		r.Schema = 1
		r.Node = node
		r.Block = strconv.FormatInt(id, 10)
		r.Resource = "block-" + r.Block
		r.Direction = "unknown"
		r.Observed = time.Now().Unix()
		tails = append(tails, r)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return fail(err)
	}
	for _, r := range tails {
		if err = m.appendMeter(tx, r); err != nil {
			return fail(err)
		}
		if _, err = tx.Exec(`UPDATE execution_budgets SET spent=spent+? WHERE instance=? AND period=?`, r.Unknown, r.Instance, r.Period); err != nil {
			return fail(err)
		}
		if err = m.sealBudget(tx, r.Instance, r.Period); err != nil {
			return fail(err)
		}
	}
	if _, err = tx.Exec(`DELETE FROM execution_blocks; UPDATE execution_meta SET blocks=0; INSERT INTO execution_streams VALUES(?,0,0,0); UPDATE execution_meta SET streams=streams+1;`, instance); err != nil {
		return fail(err)
	}
	// The boot changes at every process start. Old permits cannot create a new
	// resource; historical meter streams remain available independently.
	if _, err = tx.Exec(`UPDATE execution_admissions SET active=0,retired=1,sequence=sequence+1 WHERE instance!=? AND retired=0`, instance); err != nil {
		return fail(err)
	}
	if err = m.commit(tx); err != nil {
		return fail(err)
	}
	return m, nil
}

func (m *managedExecution) validate() error {
	var mismatch int
	// A damaged counter must never reopen admission with understated backlog.
	if m.db.QueryRow(`SELECT unacked_bytes != (SELECT coalesce(sum(length(r.body)+128),0) FROM execution_records r JOIN execution_streams s USING(instance) WHERE r.seq>s.ack) FROM execution_meta WHERE id=1`).Scan(&mismatch) != nil || mismatch != 0 {
		return errExecutionSealed
	}
	if m.db.QueryRow(`SELECT (SELECT count(*) FROM execution_meta)!=1 OR EXISTS(SELECT 1 FROM execution_meta WHERE admissions!=(SELECT count(*) FROM execution_admissions) OR budgets!=(SELECT count(*) FROM execution_budgets) OR streams!=(SELECT count(*) FROM execution_streams) OR totals!=(SELECT count(*) FROM execution_totals) OR blocks!=(SELECT count(*) FROM execution_blocks)) OR (SELECT count(*) FROM execution_blocks)>2 OR EXISTS(SELECT 1 FROM execution_streams s WHERE issued<ack OR ack<archived OR archived<0 OR issued-archived!=(SELECT count(*) FROM execution_records r WHERE r.instance=s.instance)) OR EXISTS(SELECT 1 FROM execution_records r WHERE NOT EXISTS(SELECT 1 FROM execution_streams s WHERE s.instance=r.instance AND r.seq>s.archived AND r.seq<=s.issued)) OR EXISTS(SELECT 1 FROM execution_blocks b WHERE reserved<=0 OR reserved>1048576 OR NOT EXISTS(SELECT 1 FROM execution_budgets p WHERE p.instance=b.instance AND p.period=b.period))`).Scan(&mismatch) != nil || mismatch != 0 {
		return errExecutionSealed
	}
	if m.db.QueryRow(`SELECT
 EXISTS(SELECT 1 FROM execution_admissions WHERE id IS NOT json_extract(body,'$.admission_id') OR instance IS NOT json_extract(body,'$.instance') OR purpose IS NOT json_extract(body,'$.purpose') OR command IS NOT json_extract(body,'$.command_sequence') OR active NOT IN (0,1) OR retired NOT IN (0,1) OR active+retired>1 OR sequence<1) OR
 EXISTS(SELECT 1 FROM execution_records WHERE instance IS NOT json_extract(body,'$.instance_id') OR seq IS NOT json_extract(body,'$.record_seq')) OR
 EXISTS(SELECT 1 FROM execution_totals WHERE instance IS NOT json_extract(body,'$.instance_id') OR period IS NOT json_extract(body,'$.period_id') OR resource IS NOT json_extract(body,'$.resource_id') OR direction IS NOT json_extract(body,'$.direction'))`).Scan(&mismatch) != nil || mismatch != 0 {
		return errExecutionSealed
	}
	budgets, err := m.db.Query(`SELECT instance,period,approved,spent,revision,start,end,digest FROM execution_budgets`)
	if err != nil {
		return err
	}
	for budgets.Next() {
		var instance, period, digest string
		var approved, spent, revision uint64
		var start, end int64
		if budgets.Scan(&instance, &period, &approved, &spent, &revision, &start, &end, &digest) != nil || approved > 1<<60 || spent > 1<<60 || revision == 0 || start <= 0 || end <= start || end-start > 86400 || digest != executionBudgetDigest(instance, period, approved, spent, revision, start, end) {
			budgets.Close() //nolint:sqlclosecheck // Release the single SQLite connection before the caller handles the error.
			return errExecutionSealed
		}
	}
	if err = errors.Join(budgets.Err(), budgets.Close()); err != nil {
		return err
	}
	for _, query := range []string{
		`SELECT body,digest FROM execution_admissions`,
		`SELECT body,digest FROM execution_records`,
		`SELECT body,digest FROM execution_totals`,
	} {
		rows, err := m.db.Query(query)
		if err != nil {
			return err
		}
		for rows.Next() {
			var body []byte
			var digest string
			if rows.Scan(&body, &digest) != nil || executionDigest(body) != digest {
				rows.Close() //nolint:sqlclosecheck // Release the single SQLite connection before the caller handles the error.
				return errExecutionSealed
			}
			if query == `SELECT body,digest FROM execution_admissions` {
				var a managedAdmission
				if managedDecode(body, &a) != nil || !a.valid() {
					rows.Close()
					return errExecutionSealed
				}
			} else {
				var r managedMeter
				if managedDecode(body, &r) != nil || r.Schema != 1 || r.Node != m.node || r.Written > r.Read || r.Failed > r.Read-r.Written || r.Unknown > executionMiB {
					rows.Close()
					return errExecutionSealed
				}
			}
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (m *managedExecution) install(ctx context.Context, a managedAdmission) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !a.valid() || a.Node != m.node || a.Instance != m.instance || !m.live() || !m.admit && !a.RenewOnly || !m.storage(80) {
		return errExecutionSealed
	}
	if a.RenewOnly {
		var active int
		if m.db.QueryRow(`SELECT count(*) FROM execution_admissions WHERE instance=? AND purpose='join' AND active=1 AND json_extract(body,'$.native_subject')=? AND json_extract(body,'$.subject')=?`, m.instance, a.Native, a.Subject).Scan(&active) != nil || active != 1 {
			return errExecutionSealed
		}
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	digest := executionDigest(raw)
	var old []byte
	err = m.db.QueryRowContext(ctx, `SELECT body FROM execution_admissions WHERE id=?`, a.ID).Scan(&old)
	if err == nil {
		if string(old) != string(raw) {
			return errExecutionSealed
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if a.ExpiresAt <= time.Now().Unix() || a.ExpiresAt > time.Now().Unix()+300 {
		return errExecutionSealed
	}
	var count int
	if m.db.QueryRow(`SELECT count(*) FROM execution_admissions`).Scan(&count) != nil || count >= 32768 {
		return errExecutionSealed
	}
	if a.Purpose == "connect" {
		var node, source, target int
		if m.db.QueryRow(`SELECT count(*),coalesce(sum(json_extract(body,'$.subject') IN (?,?) OR json_extract(body,'$.target') IN (?,?)),0),coalesce(sum(json_extract(body,'$.subject') IN (?,?) OR json_extract(body,'$.target') IN (?,?)),0) FROM execution_admissions WHERE instance=? AND purpose='connect' AND retired=0 AND (active=1 OR json_extract(body,'$.expires_at')>?)`, a.Subject, a.Subject, a.Subject, a.Subject, a.Target, a.Target, a.Target, a.Target, m.instance, time.Now().Unix()).Scan(&node, &source, &target) != nil || node >= m.capacity || source >= 4 || target >= 4 {
			return errExecutionSealed
		}
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer m.rollback(tx)
	if _, err = tx.ExecContext(ctx, `INSERT INTO execution_admissions VALUES(?,?,?,?,?,?,0,0,1)`, a.ID, a.Command, a.Instance, a.Purpose, raw, digest); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE execution_meta SET admissions=admissions+1`); err != nil {
		return err
	}
	if err = m.commit(tx); err != nil {
		return err
	}
	return nil
}

func (m *managedExecution) permit(grant protocol.Permit, token protocol.PermitToken) (managedAdmission, error) {
	var a managedAdmission
	var raw []byte
	if !m.live() || !m.storage(80) {
		return a, errExecutionSealed
	}
	if err := m.db.QueryRow(`SELECT body FROM execution_admissions WHERE instance=? AND retired=0 AND json_extract(body,'$.token_digest')=?`, m.instance, executionDigest([]byte(token))).Scan(&raw); err != nil {
		return a, errExecutionSealed
	}
	if managedDecode(raw, &a) != nil || (!m.admit && !a.RenewOnly) || a.Credential != grant.ID || a.Purpose != grant.Purpose || a.Native != grant.Subject || a.NativeTarget != grant.Target || a.ExpiresAt != grant.ExpiresAt {
		return a, errExecutionSealed
	}
	return a, nil
}

func (m *managedExecution) Join(grant protocol.Permit, token protocol.PermitToken, renewal bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.permit(grant, token)
	if err == nil && (a.RenewOnly && !renewal || !m.admit && !renewal) {
		err = errExecutionSealed
	}
	if err != nil {
		return err
	}
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer m.rollback(tx)
	var active int
	if tx.QueryRow(`SELECT count(*) FROM execution_admissions WHERE instance=? AND purpose='join' AND active=1`, m.instance).Scan(&active) != nil || !renewal && active >= 1024 {
		return errExecutionSealed
	}
	if _, err = tx.Exec(`UPDATE execution_admissions SET active=0,retired=1,sequence=sequence+1 WHERE instance=? AND purpose='join' AND id!=? AND active=1 AND json_extract(body,'$.native_subject')=?`, m.instance, a.ID, a.Native); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE execution_admissions SET active=1,sequence=sequence+1 WHERE id=? AND retired=0`, a.ID); err != nil {
		return err
	}
	return m.commit(tx)
}

func (m *managedExecution) Leave(id native.DeviceID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.commitPending; p != nil {
		// The registration owner calls Leave exactly once after removing its
		// live registration. No new joins are admitted while a commit is sealed.
		p.releases = append(p.releases, func() error { return m.leave(id) })
		_ = m.drainCommit()
		return
	}
	_ = m.leave(id)
}

func (m *managedExecution) leave(id native.DeviceID) error {
	if m.closed {
		return errExecutionSealed
	}
	if _, err := m.db.Exec(`UPDATE execution_admissions SET active=0,retired=1,sequence=sequence+1 WHERE instance=? AND purpose='join' AND active=1 AND json_extract(body,'$.native_subject')=?`, m.instance, id.String()); err != nil {
		m.failed = true
		return err
	}
	m.wake()
	return nil
}

func (m *managedExecution) Start(grant protocol.Permit, token protocol.PermitToken) (privateTransfer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, err := m.permit(grant, token)
	if err != nil {
		return nil, err
	}
	// A permit installed before a capacity decrease can still be outstanding.
	// Existing sessions drain normally and keep their slots until retirement.
	if len(m.sessions) >= m.capacity {
		return nil, errExecutionSealed
	}
	r, err := m.db.Exec(`UPDATE execution_admissions SET active=1,sequence=sequence+1 WHERE id=? AND active=0 AND retired=0`, a.ID)
	if err != nil {
		m.failed = true
		return nil, err
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return nil, errExecutionSealed
	}
	m.sessions[a.ID] = executionBucket{at: time.Now()}
	return &managedTransfer{owner: m, grant: a}, nil
}

func (m *managedExecution) resources(after uint64, installed string) ([]managedResource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clockFenced || m.failed || m.closed {
		return nil, errExecutionSealed
	}
	if _, err := m.db.Exec(`UPDATE execution_admissions SET retired=1,sequence=sequence+1 WHERE instance=? AND retired=0 AND active=0 AND json_extract(body,'$.expires_at')<=?`, m.instance, time.Now().Unix()); err != nil {
		m.failed = true
		return nil, err
	}
	tx, err := m.db.Begin()
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`DELETE FROM execution_admissions WHERE active=0 AND retired=1 AND json_extract(body,'$.expires_at')<?; UPDATE execution_meta SET admissions=(SELECT count(*) FROM execution_admissions)`, time.Now().Add(-5*time.Second).Unix()); err != nil {
		tx.Rollback()
		m.failed = true
		return nil, err
	}
	if err = m.commit(tx); err != nil {
		return nil, err
	}
	rows, err := m.db.Query(`SELECT id,command,sequence,active,retired FROM execution_admissions WHERE instance=? AND purpose='connect' AND ((?='' AND command>?) OR id=?) ORDER BY command LIMIT 128`, m.instance, installed, after, installed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []managedResource{}
	for rows.Next() {
		var r managedResource
		if err = rows.Scan(&r.ID, &r.Command, &r.Sequence, &r.Active, &r.Retired); err != nil {
			return nil, err
		}
		r.Reserved = 1 - r.Active - r.Retired
		out = append(out, r)
	}
	return out, rows.Err()
}
