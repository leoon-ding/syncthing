// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build linux || darwin

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"syscall"
	"time"

	native "github.com/syncthing/syncthing/lib/protocol"
	"golang.org/x/sys/unix"
)

const executionMiB = 1 << 20
const executionMaxFrame = 16 << 10

var errExecutionSealed = errors.New("managed relay execution unavailable")

// managedExecution serializes the durable resource and byte ledgers, never the
// socket writes. Control takes managedRelay.mu -> privateRelay.mu -> this lock;
// output callbacks only take this lock and never call either owner under it.
type managedExecution struct {
	mu                            sync.Mutex
	periodNow                     func() time.Time
	db                            *sql.DB
	path, node, instance, period  string
	active, admit, failed, closed bool
	clockFenced                   bool
	start, end, lastWall          int64
	deadline                      time.Time
	bandwidth                     uint64
	capacity                      int
	pending                       int
	commitPending                 *executionCommit
	waiters                       []chan struct{}
	changed                       chan struct{}
	nodeBucket                    executionBucket
	sessions                      map[string]executionBucket
	completed, sampled            uint64
	sampleAt                      time.Time
	rawRate, ewmaRate             float64
}

// Only the commit worker writes result, before closing done. The owner mutex
// protects the settlement and physical closes waiting for that outcome.
type executionCommit struct {
	done     chan struct{}
	result   error
	settled  func()
	releases []func() error
}

type executionBucket struct {
	tokens float64
	at     time.Time
}
type executionBlock struct {
	id       int64
	period   string
	reserved int
	// The socket deadline starts when this write owns durable credit.
	size     int
	deadline time.Time
}

type managedMeter struct {
	Schema     int    `json:"meter_schema"`
	Node       string `json:"node_id"`
	Instance   string `json:"instance_id"`
	Sequence   uint64 `json:"record_seq"`
	Period     string `json:"period_id"`
	Resource   string `json:"resource_id"`
	Direction  string `json:"direction"`
	Assignment string `json:"assignment_id"`
	Credential string `json:"credential_id"`
	Subject    string `json:"opaque_subject"`
	Legacy     bool   `json:"legacy_ambiguous"`
	Read       uint64 `json:"read"`
	Written    uint64 `json:"written"`
	Failed     uint64 `json:"failed"`
	Unknown    uint64 `json:"unknown_upper_bound_bytes"`
	Observed   int64  `json:"observed_at"`
	Block      string `json:"block_id,omitempty"`
}

func executionDigest(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }

func (m *managedExecution) commit(tx *sql.Tx) error {
	return m.observeCommit(tx.Commit, nil)
}

// Called under mu before handing the block to any writer. On timeout the
// caller returns no ticket. Keep the database owned until the original commit
// and, only on confirmed success, the cancellation of that exact block finish.
func (m *managedExecution) commitReservation(commit func() error, b executionBlock) error {
	err := m.observeCommit(commit, nil)
	original := m.commitPending
	if original == nil || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	cancel := &executionCommit{done: make(chan struct{})}
	m.commitPending = cancel
	go func() {
		<-original.done
		cancel.result = original.result
		if cancel.result == nil {
			cancel.result = m.discardUnissued(b)
		}
		close(cancel.done)
	}()
	return err
}

func (m *managedExecution) discardUnissued(b executionBlock) error {
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = b.remove(tx, m.instance, 0); err != nil {
		return err
	}
	result, err := tx.Exec(`UPDATE execution_meta SET blocks=blocks-1 WHERE id=1 AND blocks=1+(SELECT count(*) FROM execution_blocks)`)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(errExecutionSealed, err)
	}
	return tx.Commit()
}

func (b executionBlock) remove(tx *sql.Tx, instance string, written int) error {
	result, err := tx.Exec(`DELETE FROM execution_blocks WHERE id=? AND instance=? AND period=? AND reserved=? AND reserved>=?`, b.id, instance, b.period, b.reserved, written)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(errExecutionSealed, err)
	}
	return nil
}

// A commit timeout is an unknown outcome, not a rollback. The one outstanding
// worker retains its transaction and database until it finishes. No caller may
// return credit, start another transaction, or destroy that dependency meanwhile.
// Called with mu held, as are rollback and Close.
func (m *managedExecution) observeCommit(commit func() error, settled func()) error {
	if m.commitPending != nil || m.failed {
		return errExecutionSealed
	}
	p := &executionCommit{done: make(chan struct{}), settled: settled}
	m.commitPending = p
	deadline := time.Now().Add(time.Second)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	go func() {
		p.result = commit()
		close(p.done)
	}()
	var err error
	select {
	case <-p.done:
		err = p.result
		if time.Now().Before(deadline) {
			m.commitPending = nil
			if err == nil && settled != nil {
				settled()
			}
		} else {
			err = errors.Join(err, context.DeadlineExceeded)
		}
	case <-timer.C:
		err = context.DeadlineExceeded
	}
	if err != nil {
		m.failed = true
		m.wake()
	}
	return err
}

// Called under mu. A physical close arriving during an unknown commit stays
// attached to that worker. Only a confirmed success can finish its settlement.
func (m *managedExecution) drainCommit() error {
	p := m.commitPending
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
	default:
		return errors.New("managed commit still unresolved")
	}
	if p.result != nil {
		return errors.Join(context.DeadlineExceeded, p.result)
	}
	if p.settled != nil {
		p.settled()
		p.settled = nil
	}
	for len(p.releases) > 0 {
		if err := p.releases[0](); err != nil {
			return err
		}
		p.releases = p.releases[1:]
	}
	m.commitPending = nil
	return nil
}

func (m *managedExecution) rollback(tx *sql.Tx) {
	if m.commitPending == nil {
		_ = tx.Rollback()
	}
}
func (m *managedExecution) wake() { close(m.changed); m.changed = make(chan struct{}) }

// A wall-clock regression seals new consumption for this boot. The ledger is
// still usable to settle a previously issued block after its socket returns.
func (m *managedExecution) budgetTime() time.Time {
	now := m.periodNow()
	if now.Unix() < m.lastWall && !m.clockFenced {
		m.clockFenced = true
		m.wake()
	}
	m.lastWall = max(m.lastWall, now.Unix())
	return now
}

func (m *managedExecution) live() bool {
	now := m.budgetTime()
	return !m.clockFenced && !m.failed && !m.closed && m.active && now.Unix() >= m.start && now.Unix() < m.end && now.Before(m.deadline)
}

func (m *managedExecution) storage(percent int) bool {
	var size int64
	if m.db.QueryRow(`SELECT unacked_bytes FROM execution_meta WHERE id=1`).Scan(&size) != nil || size < 0 || size >= 256*executionMiB*int64(percent)/100 {
		return false
	}
	var stat syscall.Statfs_t
	if syscall.Statfs(m.path, &stat) != nil || stat.Bsize <= 0 {
		return false
	}
	available := stat.Bavail * uint64(stat.Bsize)
	reserve := max(uint64(1<<30), stat.Blocks*uint64(stat.Bsize)/10)
	return available >= reserve
}

func (m *managedExecution) configure(p managedPolicy, b managedBinding, enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.budgetTime()
	if m.clockFenced || m.failed || m.closed || !managedName.MatchString(p.Period) || p.Start <= 0 || p.End <= p.Start || p.End-p.Start > 86400 || p.Bandwidth == 0 || (!p.LowRate && p.Bandwidth < executionMiB) || p.Bandwidth > 1<<40 || p.Capacity < 1 || p.Capacity > 256 || enabled && (now.Unix() < p.Start || now.Unix() >= p.End) {
		return errExecutionSealed
	}
	if m.period != "" && m.period != p.Period && (m.pending != 0 || now.Unix() < m.end || p.Start < m.end) {
		return errExecutionSealed
	}
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer m.rollback(tx)
	var approved, revision uint64
	var start, end int64
	err = tx.QueryRow(`SELECT approved,revision,start,end FROM execution_budgets WHERE instance=? AND period=?`, m.instance, p.Period).Scan(&approved, &revision, &start, &end)
	if err == nil && (b.Revision < revision || b.Revision == revision && b.Grant != approved || start != p.Start || end != p.End) {
		return errExecutionSealed
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var newer int
	if err = tx.QueryRow(`SELECT count(*) FROM execution_budgets WHERE instance=? AND period<>? AND end>?`, m.instance, p.Period, p.Start).Scan(&newer); err != nil || newer != 0 {
		return errExecutionSealed
	}
	if _, err = tx.Exec(`INSERT INTO execution_budgets(instance,period,approved,spent,revision,start,end) VALUES(?,?,?,0,?,?,?) ON CONFLICT(instance,period) DO UPDATE SET approved=excluded.approved,revision=excluded.revision`, m.instance, p.Period, b.Grant, b.Revision, p.Start, p.End); err != nil {
		return err
	}
	if err = m.sealBudget(tx, m.instance, p.Period); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE execution_meta SET budgets=(SELECT count(*) FROM execution_budgets)`); err != nil {
		return err
	}
	if err = m.commit(tx); err != nil {
		return err
	}
	if m.period != p.Period {
		m.deadline = now.Add(time.Duration(p.End-now.Unix()) * time.Second)
	}
	m.period, m.start, m.end, m.bandwidth = p.Period, p.Start, p.End, p.Bandwidth
	m.capacity = p.Capacity
	m.active, m.admit = enabled, p.Mode == "enabled" && enabled
	m.wake()
	return nil
}

// Each synchronous output owns a small payload (<=16KiB) and at most one 1MiB
// reservation. At most two outputs hold credit. FIFO acquisition prevents a
// completed slow stream from jumping ahead of an already waiting healthy one.
// Actual writes are outside the lock and retain an absolute two-second limit.
func (m *managedExecution) acquire(stop <-chan struct{}, length int, session string) (*executionBlock, error) {
	const stallTimeout = 5 * time.Second
	limit := time.NewTimer(stallTimeout)
	defer limit.Stop()
	var head chan struct{}
	ticket := make(chan struct{})
	m.mu.Lock()
	if len(m.waiters) >= 512 {
		m.mu.Unlock()
		return nil, errExecutionSealed
	}
	m.waiters = append(m.waiters, ticket)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for i, t := range m.waiters {
			if t == ticket {
				m.waiters = append(m.waiters[:i], m.waiters[i+1:]...)
				break
			}
		}
		m.wake()
	}()
	for {
		select {
		case <-stop:
			return nil, context.Canceled
		default:
		}
		m.mu.Lock()
		if !m.live() {
			m.mu.Unlock()
			return nil, errExecutionSealed
		}
		// A low-rate queue may take longer than five seconds to drain.
		// Only FIFO progress renews the stall timeout, never an unrelated wake.
		if head != m.waiters[0] {
			head = m.waiters[0]
			limit.Reset(stallTimeout)
		}
		if head == ticket && m.pending < 2 {
			var remaining int64
			err := m.db.QueryRow(`SELECT approved-spent-(SELECT coalesce(sum(reserved),0) FROM execution_blocks WHERE instance=b.instance AND period=b.period) FROM execution_budgets b WHERE instance=? AND period=?`, m.instance, m.period).Scan(&remaining)
			if err != nil {
				m.failed = true
				m.mu.Unlock()
				return nil, err
			}
			required := int64(executionWriteSize(m.bandwidth, length))
			if remaining < required && m.pending == 0 {
				m.mu.Unlock()
				return nil, errExecutionSealed
			}
			if remaining >= required {
				if !m.storage(90) {
					m.mu.Unlock()
					return nil, errExecutionSealed
				}
				tx, err := m.db.Begin()
				if err != nil {
					m.failed = true
					m.mu.Unlock()
					return nil, err
				}
				reserve := min(remaining, executionMiB)
				r, err := tx.Exec(`INSERT INTO execution_blocks(instance,period,reserved) VALUES(?,?,?)`, m.instance, m.period, reserve)
				var id int64
				if err == nil {
					id, err = r.LastInsertId()
				}
				if err == nil {
					_, err = tx.Exec(`UPDATE execution_meta SET blocks=blocks+1`)
				}
				b := executionBlock{id: id, period: m.period, reserved: int(reserve)}
				if err == nil {
					err = m.commitReservation(tx.Commit, b)
				} else {
					tx.Rollback()
					m.failed = true
				}
				if err != nil {
					m.mu.Unlock()
					return nil, err
				}
				m.pending++
				m.wake()
				m.mu.Unlock()
				// Keep the FIFO position until tokens are charged. Independent
				// writers otherwise race for each refill and can starve a peer
				// until its socket deadline. Only the token wait is serialized.
				b.deadline = time.Now().Add(2 * time.Second)
				b.size, err = m.rate(session, min(length, b.reserved), b.deadline, stop)
				return &b, err
			}
		}
		changed := m.changed
		m.mu.Unlock()
		select {
		case <-changed:
		case <-stop:
			return nil, context.Canceled
		case <-limit.C:
			m.mu.Lock()
			stalled := m.waiters[0] == head
			m.mu.Unlock()
			if stalled {
				return nil, context.DeadlineExceeded
			}
		}
	}
}

func executionFill(b executionBucket, now time.Time, rate, burst float64) executionBucket {
	if b.at.IsZero() {
		b.at = now
	}
	b.tokens = min(burst, b.tokens+now.Sub(b.at).Seconds()*rate)
	b.at = now
	return b
}

// Target a quarter-second of nominal output per write, rounded down to
// whole bytes with a one-byte minimum. Normal rates retain full frames.
func executionWriteSize(rate uint64, limit int) int {
	chunk := int(min(max(uint64(1), rate/4), executionMaxFrame))
	return min(limit, chunk)
}

func (m *managedExecution) rate(id string, limit int, deadline time.Time, stop <-chan struct{}) (int, error) {
	for {
		select {
		case <-stop:
			return 0, context.Canceled
		default:
		}
		now := time.Now()
		if !now.Before(deadline) {
			return 0, context.DeadlineExceeded
		}
		m.mu.Lock()
		m.budgetTime()
		if m.clockFenced || m.failed || m.closed {
			m.mu.Unlock()
			return 0, errExecutionSealed
		}
		n := executionWriteSize(m.bandwidth, limit)
		m.nodeBucket = executionFill(m.nodeBucket, now, float64(m.bandwidth), max(executionMaxFrame, float64(m.bandwidth)-256*1024))
		bucket := executionFill(m.sessions[id], now, executionMiB, executionMiB-128*1024)
		if m.nodeBucket.tokens >= float64(n) && bucket.tokens >= float64(n) {
			m.nodeBucket.tokens -= float64(n)
			bucket.tokens -= float64(n)
			m.sessions[id] = bucket
			m.mu.Unlock()
			return n, nil
		}
		wait := max((float64(n)-m.nodeBucket.tokens)/float64(m.bandwidth), (float64(n)-bucket.tokens)/executionMiB)
		m.sessions[id] = bucket
		m.mu.Unlock()
		timer := time.NewTimer(min(time.Duration(wait*float64(time.Second))+time.Microsecond, time.Until(deadline)))
		select {
		case <-timer.C:
		case <-stop:
			timer.Stop()
			return 0, context.Canceled
		}
	}
}

type managedTransfer struct {
	configure [2]sync.Once
	owner     *managedExecution
	grant     managedAdmission
	closing   bool
	closed    bool
}

// Limit unsent bytes, leaving the congestion window and acknowledged-data
// flight size to TCP. With the default send buffer a slow link can take several
// seconds to reach the kernel's writable wakeup threshold for one 16 KiB write.
func waitExecutionSocket(destination net.Conn, configure *sync.Once) error {
	if wrapped, ok := destination.(*privateBufferedConn); ok {
		destination = wrapped.Conn
	}
	tcp, ok := destination.(*net.TCPConn)
	if !ok {
		return nil
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return err
	}
	configure.Do(func() {
		// Tuning is optional on older kernels. Readiness and the actual
		// per-ticket deadline still apply when the option is unavailable.
		_ = raw.Control(func(fd uintptr) {
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, 8192)
		})
	})
	// No data or credit is submitted by this probe. Closing the session
	// wakes netpoll. Only this pre-credit wait uses the ordinary idle bound.
	if err := destination.SetWriteDeadline(time.Now().Add(networkTimeout)); err != nil {
		return err
	}
	var pollErr error
	err = raw.Write(func(fd uintptr) bool {
		if fd > math.MaxInt32 {
			pollErr = unix.EBADF
			return true
		}
		fds := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		for {
			n, err := unix.Poll(fds[:], 0)
			if err != unix.EINTR {
				pollErr = err
				return n > 0 || err != nil
			}
		}
	})
	return errors.Join(err, pollErr)
}

func (x *managedTransfer) Write(source native.DeviceID, destination net.Conn, payload []byte, stop <-chan struct{}) (int, error) {
	m := x.owner
	side := 0
	direction, subject := "native_forward", x.grant.Subject
	if source.String() == x.grant.NativeTarget {
		side = 1
		direction, subject = "native_reverse", x.grant.Target
	} else if source.String() != x.grant.Native {
		return 0, errExecutionSealed
	}
	if len(payload) == 0 || len(payload) > executionMaxFrame {
		return 0, errExecutionSealed
	}
	total := 0
	for len(payload) > 0 {
		if err := waitExecutionSocket(destination, &x.configure[side]); err != nil {
			return total, errors.Join(err, x.settle(nil, direction, subject, len(payload), 0))
		}
		b, err := m.acquire(stop, len(payload), x.grant.ID)
		if err != nil {
			return total, errors.Join(err, x.settle(b, direction, subject, len(payload), 0))
		}
		size := b.size
		written := 0
		if err = destination.SetWriteDeadline(b.deadline); err == nil {
			written, err = destination.Write(payload[:size])
		}
		if written < 0 || written > size {
			m.mu.Lock()
			m.failed = true
			m.wake()
			m.mu.Unlock()
			return total, errExecutionSealed
		}
		total += written
		if err == nil && written != size {
			err = io.ErrShortWrite
		}
		if err != nil {
			// The proxy already read the entire frame. Count the unsent tail
			// as failed exactly once, and spend only the actual socket output.
			return total, errors.Join(err, x.settle(b, direction, subject, len(payload), written))
		}
		if err = x.settle(b, direction, subject, size, written); err != nil {
			return total, err
		}
		payload = payload[size:]
	}
	return total, nil
}

func (x *managedTransfer) settle(b *executionBlock, direction, subject string, read, written int) error {
	m := x.owner
	// The synchronous Write has returned: no queued output can later use this
	// ticket. Its durable settlement is the only point that returns credit.
	m.mu.Lock()
	defer m.mu.Unlock()
	period := m.period
	if b != nil {
		period = b.period
	}
	now := m.budgetTime()
	if m.failed || m.closed || (m.clockFenced && b == nil) {
		return errExecutionSealed
	}
	tx, e := m.db.Begin()
	if e != nil {
		m.failed = true
		return e
	}
	defer m.rollback(tx)
	var previous []byte
	r := managedMeter{Schema: 1, Node: m.node, Instance: m.instance, Period: period, Resource: x.grant.ID, Direction: direction, Assignment: x.grant.Assignment, Credential: x.grant.Credential, Subject: subject, Legacy: x.grant.Legacy}
	e = tx.QueryRow(`SELECT body FROM execution_totals WHERE instance=? AND period=? AND resource=? AND direction=?`, m.instance, period, r.Resource, direction).Scan(&previous)
	if e == nil {
		if managedDecode(previous, &r) != nil {
			m.failed = true
			return errExecutionSealed
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		m.failed = true
		return e
	}
	if read < 0 || written < 0 || written > read {
		m.failed = true
		return errExecutionSealed
	}
	readBytes, writtenBytes := uint64(read), uint64(written)
	r.Read += readBytes
	r.Written += writtenBytes
	r.Failed += readBytes - writtenBytes
	r.Observed = max(r.Observed, now.Unix())
	raw, e := json.Marshal(r)
	if e != nil {
		m.failed = true
		return e
	}
	if _, e = tx.Exec(`INSERT INTO execution_totals VALUES(?,?,?,?,?,?,1) ON CONFLICT(instance,period,resource,direction) DO UPDATE SET body=excluded.body,digest=excluded.digest,dirty=1`, m.instance, period, r.Resource, direction, raw, executionDigest(raw)); e != nil {
		m.failed = true
		return e
	}
	if b != nil {
		if _, e = tx.Exec(`UPDATE execution_budgets SET spent=spent+? WHERE instance=? AND period=?`, written, m.instance, period); e != nil {
			m.failed = true
			return e
		}
		if e = m.sealBudget(tx, m.instance, period); e != nil {
			m.failed = true
			return e
		}
		if e = b.remove(tx, m.instance, written); e != nil {
			m.failed = true
			return e
		}
	}
	if _, e = tx.Exec(`UPDATE execution_meta SET blocks=(SELECT count(*) FROM execution_blocks),totals=(SELECT count(*) FROM execution_totals)`); e != nil {
		m.failed = true
		return e
	}
	return m.observeCommit(tx.Commit, func() {
		if b != nil {
			m.pending--
		}
		m.completed += writtenBytes
		m.wake()
	})
}

func (x *managedTransfer) Close() error {
	m := x.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	if x.closed {
		return nil
	}
	if p := m.commitPending; p != nil {
		if !x.closing {
			p.releases = append(p.releases, x.retire)
			x.closing = true
		}
		return m.drainCommit()
	}
	return x.retire()
}

// Both output runners have ended before the session owner calls Close.
func (x *managedTransfer) retire() error {
	m := x.owner
	if m.closed {
		return errExecutionSealed
	}
	if _, err := m.db.Exec(`UPDATE execution_admissions SET active=0,retired=1,sequence=sequence+1 WHERE id=? AND active=1`, x.grant.ID); err != nil {
		m.failed = true
		return err
	}
	x.closed = true
	delete(m.sessions, x.grant.ID)
	m.wake()
	return nil
}

func (m *managedExecution) status() (bool, uint64, uint64, float64, float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var remaining uint64
	var balance int64
	_ = m.drainCommit() // Reporting may finish a physical close while the node stays sealed.
	ready := m.live() && m.storage(80)
	if ready && m.db.QueryRow(`SELECT approved-spent-(SELECT coalesce(sum(reserved),0) FROM execution_blocks WHERE instance=b.instance AND period=b.period) FROM execution_budgets b WHERE instance=? AND period=?`, m.instance, m.period).Scan(&balance) != nil {
		m.failed = true
		ready = false
	}
	now := time.Now()
	if now.Sub(m.sampleAt) >= 5*time.Second {
		m.rawRate = float64(m.completed-m.sampled) / now.Sub(m.sampleAt).Seconds()
		m.ewmaRate = .25*m.rawRate + .75*m.ewmaRate
		m.sampleAt = now
		m.sampled = m.completed
	}
	remaining = uint64(max(0, balance))
	return ready, remaining, uint64(max(0, -balance)), m.rawRate, m.ewmaRate
}

func (m *managedExecution) appendMeter(tx *sql.Tx, r managedMeter) error {
	if err := tx.QueryRow(`UPDATE execution_streams SET issued=issued+1 WHERE instance=? RETURNING issued`, r.Instance).Scan(&r.Sequence); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO execution_records VALUES(?,?,?,?,0)`, r.Instance, r.Sequence, raw, executionDigest(raw)); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE execution_meta SET unacked_bytes=unacked_bytes+? WHERE id=1`, len(raw)+128)
	return err
}

func (m *managedExecution) meters(instance string, ack uint64) (string, []managedMeter, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clockFenced || m.failed || m.closed {
		return "", nil, errExecutionSealed
	}
	if instance == "" {
		instance = m.instance
	}
	tx, err := m.db.Begin()
	if err != nil {
		return "", nil, err
	}
	defer m.rollback(tx)
	var issued, old uint64
	if tx.QueryRow(`SELECT issued,ack FROM execution_streams WHERE instance=?`, instance).Scan(&issued, &old) != nil || ack > issued {
		return "", nil, errExecutionSealed
	}
	if ack > old {
		if _, err = tx.Exec(`UPDATE execution_meta SET unacked_bytes=unacked_bytes-(SELECT coalesce(sum(length(body)+128),0) FROM execution_records WHERE instance=? AND seq>? AND seq<=?) WHERE id=1`, instance, old, ack); err != nil {
			return "", nil, err
		}
		if _, err = tx.Exec(`UPDATE execution_records SET acked_at=? WHERE instance=? AND seq>? AND seq<=?`, time.Now().Unix(), instance, old, ack); err != nil {
			return "", nil, err
		}
		if _, err = tx.Exec(`UPDATE execution_streams SET ack=? WHERE instance=?`, ack, instance); err != nil {
			return "", nil, err
		}
	}
	if _, err = tx.Exec(`UPDATE execution_streams AS s SET archived=max(archived,coalesce((SELECT min(seq)-1 FROM execution_records r WHERE r.instance=s.instance AND r.seq<=s.ack AND (r.acked_at=0 OR r.acked_at>?)),s.ack)); DELETE FROM execution_records WHERE seq<=(SELECT archived FROM execution_streams WHERE instance=execution_records.instance)`, time.Now().Add(-24*time.Hour).Unix()); err != nil {
		return "", nil, err
	}
	rows, err := tx.Query(`SELECT t.rowid,t.body FROM execution_totals t WHERE dirty=1 AND NOT EXISTS(SELECT 1 FROM execution_records r JOIN execution_streams s USING(instance) WHERE r.instance=t.instance AND r.seq>s.ack AND json_extract(r.body,'$.period_id')=t.period AND json_extract(r.body,'$.resource_id')=t.resource AND json_extract(r.body,'$.direction')=t.direction) ORDER BY t.rowid LIMIT 32`)
	if err != nil {
		return "", nil, err
	}
	type pending struct {
		id    int64
		meter managedMeter
	}
	var pendingRows []pending
	for rows.Next() {
		var raw []byte
		var p pending
		if rows.Scan(&p.id, &raw) != nil || managedDecode(raw, &p.meter) != nil {
			rows.Close() //nolint:sqlclosecheck // Release the single SQLite connection before the caller handles the error.
			return "", nil, errExecutionSealed
		}
		pendingRows = append(pendingRows, p)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", nil, err
	}
	for _, p := range pendingRows {
		if err = m.appendMeter(tx, p.meter); err != nil {
			return "", nil, err
		}
		if _, err = tx.Exec(`UPDATE execution_totals SET dirty=0 WHERE rowid=?`, p.id); err != nil {
			return "", nil, err
		}
	}
	if err = m.commit(tx); err != nil {
		return "", nil, err
	}
	reported := m.instance
	err = m.db.QueryRow(`SELECT instance FROM execution_streams WHERE issued>ack ORDER BY rowid LIMIT 1`).Scan(&reported)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", nil, err
	}
	rows, err = m.db.Query(`SELECT r.body FROM execution_records r JOIN execution_streams s USING(instance) WHERE r.instance=? AND r.seq>s.ack ORDER BY seq LIMIT 32`, reported)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	out := []managedMeter{}
	for rows.Next() {
		var raw []byte
		var r managedMeter
		if rows.Scan(&raw) != nil || managedDecode(raw, &r) != nil {
			return "", nil, errExecutionSealed
		}
		out = append(out, r)
	}
	return reported, out, rows.Err()
}

func (m *managedExecution) seal() {
	m.mu.Lock()
	m.active = false
	m.admit = false
	m.wake()
	m.mu.Unlock()
}

func (m *managedExecution) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.drainCommit(); err != nil {
		return err
	}
	if m.pending != 0 || len(m.waiters) != 0 {
		return fmt.Errorf("managed outputs still draining: %d", m.pending)
	}
	m.closed = true
	return m.db.Close()
}

func executionBudgetDigest(instance, period string, approved, spent, revision uint64, start, end int64) string {
	raw, _ := json.Marshal([]any{instance, period, approved, spent, revision, start, end}) //nolint:errchkjson // The on-disk digest uses a fixed JSON tuple of strings and integers.
	return executionDigest(raw)
}

func (m *managedExecution) sealBudget(tx *sql.Tx, instance, period string) error {
	var approved, spent, revision uint64
	var start, end int64
	if err := tx.QueryRow(`SELECT approved,spent,revision,start,end FROM execution_budgets WHERE instance=? AND period=?`, instance, period).Scan(&approved, &spent, &revision, &start, &end); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE execution_budgets SET digest=? WHERE instance=? AND period=?`, executionBudgetDigest(instance, period, approved, spent, revision, start, end), instance, period)
	return err
}
