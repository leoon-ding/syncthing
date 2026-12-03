// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/netutil"
	_ "modernc.org/sqlite"
)

// managedRelay owns authenticated configuration and its durable receipts.
// privateRelay owns registrations/sessions; managedExecution owns durable
// admission, shared output credit and meters. Startup never restores activation.
type managedRelay struct {
	closeMu                     sync.Mutex
	closeDone, httpDone, active bool
	mu                          sync.Mutex
	config                      managedConfig
	owner                       *privateRelay
	db                          *sql.DB
	lock                        *os.File
	server                      *http.Server
	done                        chan error
	current                     managedRequest
	revision                    uint64
	sequence                    uint64
	session                     net.Conn
	challenge                   string
	uncertain                   bool
	closed                      bool
	execution                   *managedExecution
}
type managedConfig struct {
	Node          string   `json:"node_id"`
	Deployment    string   `json:"deployment_id"`
	Generation    string   `json:"start_generation"`
	StateDir      string   `json:"state_dir"`
	Authority     string   `json:"launch_authority_file"`
	Listen        string   `json:"listen"`
	CA            string   `json:"ca_file"`
	Certificate   string   `json:"certificate_file"`
	Key           string   `json:"key_file"`
	ControllerPin string   `json:"controller_spki_sha256"`
	Addresses     []string `json:"controller_addresses"`
}
type managedBinding struct {
	EvidenceDigest string `json:"evidence_digest,omitempty"`
	Instance       string `json:"instance"`
	Boot           string `json:"boot"`
	Generation     string `json:"generation"`
	Deployment     string `json:"deployment"`
	Revision       uint64 `json:"revision"`
	Digest         string `json:"digest"`
	Period         string `json:"period"`
	Approved       uint64 `json:"approved"`
	PriorSpent     uint64 `json:"prior_spent"`
	Grant          uint64 `json:"grant"`
	Fenced         bool   `json:"fenced"`
}
type managedRequest struct {
	Node          string            `json:"node_id"`
	Challenge     string            `json:"challenge"`
	Operation     string            `json:"operation_id"`
	Nonce         string            `json:"nonce"`
	Revision      uint64            `json:"revision"`
	Expected      uint64            `json:"expected_revision"`
	Instance      string            `json:"instance"`
	Policy        json.RawMessage   `json:"policy,omitempty"`
	Binding       *managedBinding   `json:"binding,omitempty"`
	Secrets       map[string][]byte `json:"secrets,omitempty"`
	Keys          map[string][]byte `json:"verification_keys,omitempty"`
	Admission     *managedAdmission `json:"admission,omitempty"`
	After         uint64            `json:"after_command,omitempty"`
	MeterAck      uint64            `json:"meter_ack,omitempty"`
	MeterInstance string            `json:"meter_instance,omitempty"`
}
type managedPolicy struct {
	LowRate    bool   `json:"allow_low_bandwidth,omitempty"`
	Node       string `json:"node_id"`
	Kind       string `json:"kind"`
	Mode       string `json:"mode"`
	Deployment string `json:"deployment_id"`
	Generation string `json:"start_generation"`
	Period     string `json:"period_id"`
	Budget     uint64 `json:"period_budget_bytes"`
	Start      int64  `json:"period_start,omitempty"`
	End        int64  `json:"period_end,omitempty"`
	Bandwidth  uint64 `json:"bandwidth_bytes_per_second"`
	Capacity   int    `json:"capacity"`
	Native     struct {
		Device string `json:"device_id"`
		Issuer string `json:"issuer"`
		KeyID  string `json:"key_id"`
	} `json:"native"`
}
type managedReport struct {
	Schema          int               `json:"schema_version"`
	Node            string            `json:"node_id"`
	Challenge       string            `json:"challenge"`
	Sequence        uint64            `json:"sequence"`
	Instance        string            `json:"instance"`
	Boot            string            `json:"boot"`
	Deployment      string            `json:"deployment_id"`
	Generation      string            `json:"start_generation"`
	Revision        uint64            `json:"applied_revision"`
	Digest          string            `json:"applied_digest"`
	Active          bool              `json:"active"`
	Sealed          bool              `json:"sealed"`
	Resources       uint64            `json:"resources"`
	Keys            []string          `json:"accepted_key_fingerprints"`
	Binding         *managedBinding   `json:"binding,omitempty"`
	CostReady       bool              `json:"cost_execution_ready"`
	Deficit         uint64            `json:"budget_deficit_bytes"`
	Remaining       uint64            `json:"remaining_bytes"`
	WrittenRate     float64           `json:"written_rate"`
	EWMARate        float64           `json:"ewma_rate"`
	Registrations   uint64            `json:"registrations"`
	Admissions      []managedResource `json:"admissions,omitempty"`
	Installed       string            `json:"installed_admission,omitempty"`
	AdmissionDigest string            `json:"admission_digest,omitempty"`
	Meters          []managedMeter    `json:"meters,omitempty"`
	MeterInstance   string            `json:"meter_instance,omitempty"`
}

var managedName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

type managedConnection struct{}

func managedDecode(raw []byte, target any) error {
	if len(raw) > 65536 {
		return errors.New("oversized control input")
	}
	// Reject duplicate keys at every nesting level, including the opaque policy.
	d := json.NewDecoder(bytes.NewReader(raw))
	var walk func() error
	walk = func() error {
		tok, e := d.Token()
		if e != nil {
			return e
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, e := d.Token()
				if e != nil {
					return e
				}
				s, ok := key.(string)
				if !ok || seen[s] {
					return errors.New("duplicate control field")
				}
				seen[s] = true
				if e = walk(); e != nil {
					return e
				}
			}
		case '[':
			for d.More() {
				if e = walk(); e != nil {
					return e
				}
			}
		default:
			return errors.New("invalid control input")
		}
		_, e = d.Token()
		return e
	}
	if e := walk(); e != nil {
		return e
	}
	if _, e := d.Token(); e != io.EOF {
		return errors.New("trailing input")
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(target)
}

func managedPrivate(path string, dir bool) error {
	st, e := os.Lstat(path) // #nosec G703 -- The launch manifest selects this host path; this call checks its type and permissions.
	if e != nil {
		return e
	}
	owner, ok := st.Sys().(*syscall.Stat_t)
	if !ok || (owner.Uid != 0 && int64(owner.Uid) != int64(os.Geteuid())) || st.Mode().Perm()&0o077 != 0 || (dir && !st.IsDir()) || (!dir && !st.Mode().IsRegular()) {
		return errors.New("unprotected managed state")
	}
	return nil
}

func managedAuthority(c managedConfig) error {
	if e := managedPrivate(c.Authority, false); e != nil {
		return e
	}
	raw, e := os.ReadFile(c.Authority)
	if e != nil {
		return e
	}
	var authority struct {
		Node       string `json:"node_id"`
		Deployment string `json:"deployment_id"`
		Generation string `json:"generation"`
	}
	if len(raw) > 4096 || managedDecode(raw, &authority) != nil || authority.Node != c.Node || authority.Deployment != c.Deployment || authority.Generation != c.Generation {
		return errors.New("launch generation revoked")
	}
	return nil
}

func managedRole(c *x509.Certificate, role string) bool {
	for _, u := range c.URIs {
		if u.String() == role {
			return true
		}
	}
	return false
}

func startManagedRelay(p *privateRelay) (*managedRelay, error) {
	path := os.Getenv("LIBSCM_RELAY_CONTROL")
	if path == "" {
		return nil, nil //nolint:nilnil // Unmanaged mode has no control listener to close.
	}
	if p == nil {
		return nil, errors.New("managed native relay requires private mode")
	}
	if e := managedPrivate(path, false); e != nil {
		return nil, e
	}
	raw, e := os.ReadFile(path) // #nosec G703 -- The operator supplies the checked private control file in the immutable launch environment.
	if e != nil {
		return nil, e
	}
	var c managedConfig
	if managedDecode(raw, &c) != nil || !managedName.MatchString(c.Node) || !managedName.MatchString(c.Deployment) || !managedName.MatchString(c.Generation) || len(c.Addresses) < 1 || len(c.Addresses) > 8 {
		return nil, errors.New("invalid managed configuration")
	}
	// Pin the launch generation in the immutable workload environment. A
	// previously approved container must not borrow a successor's generation
	// merely because its shared configuration file has been replaced.
	if os.Getenv("LIBSCM_RELAY_GENERATION") != c.Generation {
		return nil, errors.New("workload launch generation mismatch")
	}
	if e = managedPrivate(c.StateDir, true); e != nil {
		return nil, e
	}
	if e = managedAuthority(c); e != nil {
		return nil, e
	}
	m := &managedRelay{config: c, owner: p, done: make(chan error, 1)}
	success := false
	defer func() {
		if !success {
			if m.execution != nil {
				_ = m.execution.Close()
			}
			if m.db != nil {
				m.db.Close()
			}
			if m.lock != nil {
				m.lock.Close()
			}
		}
	}()
	m.lock, e = os.OpenFile(filepath.Join(c.StateDir, "payload.lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(m.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		return nil, errors.New("state volume already owned")
	}
	if e = managedAuthority(c); e != nil {
		return nil, e
	}
	file := filepath.Join(c.StateDir, "relay-node.sqlite")
	if e = managedPrivate(file, false); e != nil {
		return nil, e
	}
	marker, e := os.ReadFile(filepath.Join(c.StateDir, "relay-node.initialized"))
	if e != nil {
		return nil, e
	}
	u := url.URL{Scheme: "file", Path: file}
	params := u.Query()
	params.Set("mode", "rw")
	params.Add("_pragma", "journal_mode(WAL)")
	params.Add("_pragma", "synchronous(FULL)")
	params.Add("_pragma", "fullfsync(ON)")
	params.Add("_pragma", "busy_timeout(1000)")
	u.RawQuery = params.Encode()
	m.db, e = sql.Open("sqlite", u.String())
	if e != nil {
		return nil, e
	}
	m.db.SetMaxOpenConns(1)
	var version int
	var node, identity, integrity string
	var saved []byte
	if m.db.QueryRow("PRAGMA user_version").Scan(&version) != nil || (version < 1 || version > executionSchemaVersion) || m.db.QueryRow("PRAGMA quick_check").Scan(&integrity) != nil || integrity != "ok" || m.db.QueryRow("SELECT node,identity,revision,input FROM node_meta").Scan(&node, &identity, &m.revision, &saved) != nil || node != c.Node || string(marker) != identity+"\n" {
		return nil, errors.New("managed state requires recovery")
	}
	if e = m.validateSaved(saved); e != nil {
		return nil, e
	}
	if len(saved) > 0 {
		if managedDecode(saved, &m.current) != nil {
			return nil, errors.New("invalid saved control state")
		}
		var policy managedPolicy
		if json.Unmarshal(m.current.Policy, &policy) != nil || policy.Mode == "deleted" {
			return nil, errors.New("node has been retired")
		}
	}
	m.execution, e = openManagedExecution(file, c.Node, p.boot)
	if e != nil {
		return nil, e
	}
	if e = managedPrivate(c.Key, false); e != nil {
		return nil, e
	}
	cert, e := tls.LoadX509KeyPair(c.Certificate, c.Key)
	if e != nil {
		return nil, e
	}
	leaf, e := x509.ParseCertificate(cert.Certificate[0])
	if e != nil || !managedRole(leaf, "urn:libscm:relay:"+c.Node) {
		return nil, errors.New("invalid node certificate role")
	}
	ca, e := os.ReadFile(c.CA)
	if e != nil {
		return nil, e
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid management CA")
	}
	pin, e := hex.DecodeString(c.ControllerPin)
	if e != nil || len(pin) != 32 {
		return nil, errors.New("invalid controller pin")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, VerifyConnection: func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("no controller")
		}
		leaf := cs.PeerCertificates[0]
		sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
		if !bytes.Equal(sum[:], pin) || !managedRole(leaf, "urn:libscm:discovery-controller") {
			return errors.New("unapproved controller")
		}
		return nil
	}}
	for _, ip := range c.Addresses {
		if net.ParseIP(ip) == nil {
			return nil, errors.New("controller address must be an IP")
		}
	}
	host, _, e := net.SplitHostPort(c.Listen)
	if e != nil || net.ParseIP(host) == nil {
		return nil, errors.New("management listener requires explicit IP")
	}
	var listen net.ListenConfig
	listener, e := listen.Listen(context.Background(), "tcp", c.Listen)
	if e != nil {
		return nil, e
	}
	p.mu.Lock()
	p.managed = true
	p.execution = m.execution
	p.keys = map[string]ed25519.PublicKey{}
	p.keyNotAfter = map[string]int64{}
	p.mu.Unlock()
	// Restore verification material only; startup never restores activation.
	if len(saved) > 0 {
		m.applyKeys(m.current.Keys)
	}
	m.server = &http.Server{Handler: m, TLSConfig: tlsConfig, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 4 * time.Second, MaxHeaderBytes: 8192, ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, managedConnection{}, conn)
	}}
	go func() { m.done <- m.server.ServeTLS(netutil.LimitListener(listener, 8), "", "") }()
	success = true
	fmt.Printf("Managed relay instance: %s\n", p.boot)
	return m, nil
}

// Recovery accepts only a receipt whose revision, policy and durable operation
// agree. Activation is never restored, even when the receipt is intact.
func (m *managedRelay) validateSaved(saved []byte) error {
	var count, metaCount int
	var max uint64
	if m.db.QueryRow("SELECT count(*) FROM node_meta").Scan(&metaCount) != nil || metaCount != 1 || m.db.QueryRow("SELECT count(*),coalesce(max(revision),0) FROM operations").Scan(&count, &max) != nil || count > 100000 || max != m.revision {
		return errors.New("control history mismatch")
	}
	if m.revision == 0 {
		if len(saved) != 0 || count != 0 {
			return errors.New("invalid empty state")
		}
		return nil
	}
	var q managedRequest
	var p managedPolicy
	if managedDecode(saved, &q) != nil || json.Unmarshal(q.Policy, &p) != nil || q.Node != m.config.Node || p.Node != m.config.Node || p.Kind != "native" || p.Native.Device != m.owner.audience || p.Native.Issuer != m.owner.issuer || q.Revision != m.revision || q.Binding == nil || q.Binding.Revision != m.revision || len(q.Keys) != 1 || len(q.Keys[p.Native.KeyID]) != ed25519.PublicKeySize || len(q.Secrets) != 0 {
		return errors.New("saved policy mismatch")
	}
	h := sha256.Sum256(q.Policy)
	if q.Binding.Digest != hex.EncodeToString(h[:]) {
		return errors.New("saved policy digest mismatch")
	}
	canonical, err := json.Marshal(q)
	if err != nil {
		return err
	}
	h = sha256.Sum256(canonical)
	var digest []byte
	var revision uint64
	if m.db.QueryRow("SELECT digest,revision FROM operations WHERE id=?", q.Operation).Scan(&digest, &revision) != nil || revision != m.revision || !bytes.Equal(h[:], digest) {
		return errors.New("saved operation mismatch")
	}
	return nil
}

func (m *managedRelay) applyKeys(keys map[string][]byte) {
	m.owner.mu.Lock()
	defer m.owner.mu.Unlock()
	m.owner.keys = map[string]ed25519.PublicKey{}
	for id, key := range keys {
		m.owner.keys[id] = append(ed25519.PublicKey(nil), key...)
	}
}

func (m *managedRelay) report(q managedRequest) (managedReport, error) {
	m.sequence++
	r := managedReport{Schema: 1, Node: m.config.Node, Challenge: q.Challenge, Sequence: m.sequence, Instance: m.owner.boot, Boot: m.owner.boot, Deployment: m.config.Deployment, Generation: m.config.Generation, Revision: m.revision, Sealed: true, Keys: []string{}, Binding: m.current.Binding}
	if m.current.Binding != nil {
		r.Digest = m.current.Binding.Digest
	}
	m.owner.mu.Lock()
	if m.owner.active < 0 {
		m.owner.mu.Unlock()
		return r, errExecutionSealed
	}
	r.Resources = uint64(m.owner.active)
	r.Registrations = uint64(len(m.owner.registrations))
	for _, key := range m.owner.keys {
		h := sha256.Sum256(append([]byte("native-verification-v1"), key...))
		r.Keys = append(r.Keys, hex.EncodeToString(h[:]))
	}
	m.owner.mu.Unlock()
	r.CostReady, r.Remaining, r.Deficit, r.WrittenRate, r.EWMARate = m.execution.status()
	var p managedPolicy
	_ = json.Unmarshal(m.current.Policy, &p)
	r.Active = m.active && r.CostReady && p.Mode == "enabled"
	r.Sealed = !r.Active
	var err error
	if q.Admission != nil {
		r.Installed = q.Admission.ID
		raw, err := json.Marshal(q.Admission)
		if err != nil {
			return r, err
		}
		r.AdmissionDigest = executionDigest(raw)
	}
	r.Admissions, err = m.execution.resources(q.After, r.Installed)
	if err != nil {
		return r, err
	}
	r.MeterInstance, r.Meters, err = m.execution.meters(q.MeterInstance, q.MeterAck)
	return r, err
}

func (m *managedRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	host, _, e := net.SplitHostPort(r.RemoteAddr)
	approved := false
	for _, ip := range m.config.Addresses {
		approved = approved || host == ip
	}
	if e != nil || !approved || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || r.Method != http.MethodPost {
		http.Error(w, "unavailable", http.StatusForbidden)
		return
	}
	raw, e := io.ReadAll(io.LimitReader(r.Body, 65537))
	var q managedRequest
	if e != nil || managedDecode(raw, &q) != nil || q.Node != m.config.Node || !managedName.MatchString(q.Challenge) {
		http.Error(w, "invalid control request", http.StatusBadRequest)
		return
	}
	conn, _ := r.Context().Value(managedConnection{}).(net.Conn)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.uncertain {
		http.Error(w, "state unavailable", http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/control/v1/challenge":
		m.session = conn
		m.challenge = q.Challenge
	case "/control/v1/apply", "/control/v1/activate", "/control/v1/admit":
		if conn == nil || conn != m.session || q.Challenge != m.challenge || q.Instance != m.owner.boot || managedAuthority(m.config) != nil {
			http.Error(w, "stale management session", http.StatusConflict)
			return
		}
		switch r.URL.Path {
		case "/control/v1/apply":
			if e = m.apply(r.Context(), q); e != nil {
				http.Error(w, "control apply rejected", http.StatusConflict)
				return
			}
		case "/control/v1/admit":
			if q.Admission == nil || q.Expected != m.revision || q.Revision != m.revision {
				http.Error(w, "admission conflict", http.StatusConflict)
				return
			}
			if e = m.execution.install(r.Context(), *q.Admission); e != nil {
				http.Error(w, "admission unavailable", http.StatusConflict)
				return
			}
		default:
			if m.current.Binding == nil || q.Binding == nil || *m.current.Binding != *q.Binding || q.Operation != m.current.Operation || q.Nonce != m.current.Nonce || q.Expected != m.revision || q.Revision != m.revision {
				http.Error(w, "activation conflict", http.StatusConflict)
				return
			}
			var p managedPolicy
			if json.Unmarshal(m.current.Policy, &p) != nil {
				http.Error(w, "policy unavailable", http.StatusServiceUnavailable)
				return
			}
			if e = m.execution.configure(p, *m.current.Binding, p.Mode == "enabled" || p.Mode == "draining"); e != nil && p.Start != 0 {
				http.Error(w, "execution unavailable", http.StatusConflict)
				return
			}
			m.active = e == nil && p.Mode == "enabled"
		}
	default:
		http.NotFound(w, r)
		return
	}
	report, e := m.report(q)
	if e != nil {
		http.Error(w, "execution requires recovery", http.StatusServiceUnavailable)
		return
	}
	body, err := json.Marshal(report)
	if err != nil {
		http.Error(w, "invalid control report", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(append(body, '\n'))
}

func (m *managedRelay) apply(ctx context.Context, q managedRequest) error {
	if q.Revision == 0 || q.Revision > 1<<63-1 || q.Expected != m.revision {
		return errors.New("expected revision conflict")
	}
	var p managedPolicy
	if json.Unmarshal(q.Policy, &p) != nil || p.Node != m.config.Node || p.Kind != "native" || p.Deployment != m.config.Deployment || p.Generation != m.config.Generation || p.Native.Device != m.owner.audience || p.Native.Issuer != m.owner.issuer || !managedName.MatchString(q.Operation) || !managedName.MatchString(q.Nonce) || q.Binding == nil || len(q.Secrets) != 0 || len(q.Keys) != 1 {
		return errors.New("invalid managed policy")
	}
	if p.Mode != "" && p.Mode != "enabled" && p.Mode != "stopped" && p.Mode != "draining" && p.Mode != "deleted" {
		return errors.New("invalid mode")
	}
	if len(q.Keys[p.Native.KeyID]) != ed25519.PublicKeySize {
		return errors.New("invalid verification key")
	}
	hash := sha256.Sum256(q.Policy)
	b := q.Binding
	grant := uint64(0)
	if b.PriorSpent < b.Approved {
		grant = b.Approved - b.PriorSpent
	}
	if b.Instance != m.owner.boot || b.Boot != m.owner.boot || b.Generation != p.Generation || b.Deployment != p.Deployment || b.Revision != q.Revision || b.Digest != hex.EncodeToString(hash[:]) || b.Period != p.Period || b.Approved != p.Budget || b.Approved == 0 || b.Approved > 1<<60 || b.PriorSpent > 1<<60 || b.Grant != grant || b.Fenced {
		return errors.New("invalid binding")
	}
	q.Challenge = ""
	q.Expected = 0
	canonical, err := json.Marshal(q)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(canonical)
	tx, e := m.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var old []byte
	var revision uint64
	e = tx.QueryRowContext(ctx, "SELECT digest,revision FROM operations WHERE id=?", q.Operation).Scan(&old, &revision)
	if e == nil {
		if !bytes.Equal(old, digest[:]) || revision != m.revision || q.Revision != m.revision || m.current.Instance != q.Instance {
			return errors.New("operation conflict")
		}
		return nil
	}
	if !errors.Is(e, sql.ErrNoRows) || q.Revision <= m.revision {
		return errors.New("stale revision")
	}
	// Expected revision was validated before removing volatile request fields.
	var count int
	if tx.QueryRowContext(ctx, "SELECT count(*) FROM operations").Scan(&count) != nil || count >= 100000 {
		return errors.New("control history full")
	}
	if _, e = tx.ExecContext(ctx, "INSERT INTO operations VALUES(?,?,?)", q.Operation, digest[:], q.Revision); e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, "UPDATE node_meta SET revision=?,input=?", q.Revision, canonical); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		m.uncertain = true
		m.active = false
		// A failed SQLite COMMIT can leave the control connection holding
		// the writer lock. Release it so in-flight output can still settle
		// through the execution owner's separate connection.
		closeErr := m.db.Close()
		m.execution.seal()
		m.owner.abortManagedSessions()
		return errors.Join(e, closeErr)
	}
	m.current = q
	m.revision = q.Revision
	m.active = false
	m.execution.mu.Lock()
	m.execution.admit = false
	m.execution.mu.Unlock()
	if p.Mode == "stopped" || p.Mode == "deleted" {
		m.execution.seal()
		m.owner.abortManagedSessions()
	}
	m.applyKeys(q.Keys)
	return nil
}

func (m *managedRelay) Close() error {
	m.closeMu.Lock()
	defer m.closeMu.Unlock()
	if m.closeDone {
		return nil
	}
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.execution.seal()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if e := m.server.Shutdown(ctx); e != nil {
		return e
	}
	if !m.httpDone {
		if e := <-m.done; !errors.Is(e, http.ErrServerClosed) {
			return e
		}
		m.httpDone = true
	}
	if e := m.owner.shutdown(ctx); e != nil {
		return e
	}
	if e := m.execution.Close(); e != nil {
		return e
	}
	if e := m.db.Close(); e != nil {
		return e
	}
	if e := m.lock.Close(); e != nil {
		return e
	}
	m.closeDone = true
	return nil
}
