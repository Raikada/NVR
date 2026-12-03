// Package api: the durable audit log in production.
//
// The hash chain (audit_chain.go) writes through a sink. Until this
// file the sink in a running recorder was the in-memory ring, so the
// log held 4,096 entries and was empty after every restart. This
// installs the disk-backed buffer (audit_disk_buffer.go) at startup
// and keeps it compacted, and gives readers a way past the ring.
package api //nolint:revive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
)

// auditCompactEvery is how often the retention compaction runs.
const auditCompactEvery = 24 * time.Hour

// OpenDurableAudit opens (or creates) the audit log under dir and
// makes it the sink of the recorder's audit chain, so entries survive
// restarts and the chain continues from where it stopped. It returns
// a function that stops the compaction loop and closes the log.
//
// A log that fails verification is not silently reused and does not
// stop the recorder from starting: it is set aside next to the new
// log (audit-chain.log.corrupt-<unix time>), a new chain is begun,
// and its first entry (audit.chain_reset) says so.
func OpenDurableAudit(dir string, maxDiskBytes int64, retentionDays int, log logger.Writer) (func(), error) {
	opts := AuditDiskBufferOptions{Dir: dir, MaxDiskBytes: maxDiskBytes, RetentionDays: retentionDays}
	buf, err := OpenAuditDiskBuffer(opts)
	var setAside, reason string
	if errors.Is(err, ErrAuditChainCorrupt) {
		reason = err.Error()
		logPath := filepath.Join(dir, auditDiskLogFilename)
		setAside = fmt.Sprintf("%s.corrupt-%d", auditDiskLogFilename, time.Now().Unix())
		if rerr := os.Rename(logPath, filepath.Join(dir, setAside)); rerr != nil {
			return nil, fmt.Errorf("audit log failed verification (%v) and could not be set aside: %w", err, rerr)
		}
		_ = os.Rename(logPath+".anchor", filepath.Join(dir, setAside+".anchor"))
		buf, err = OpenAuditDiskBuffer(opts)
	}
	if err != nil {
		return nil, err
	}
	installAuditDiskSink(buf)

	if setAside != "" {
		if log != nil {
			log.Log(logger.Error, "audit log failed verification and was set aside as %s; a new chain starts now: %s", setAside, reason)
		}
		_, _ = defaultAuditChain().Append(defs.AuditLogEntryInput{
			ActorKind:    defs.AuditActorKindSystem,
			Action:       "audit.chain_reset",
			Outcome:      defs.AuditOutcomeFailure,
			ResourceKind: "audit_log",
			Attributes:   map[string]string{"set_aside": setAside, "reason": reason},
		}, "", "")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		compact := func() {
			if err := buf.Compact(time.Now()); err != nil && log != nil {
				log.Log(logger.Warn, "audit log compaction: %v", err)
			}
		}
		compact()
		last := time.Now()
		tick := time.NewTicker(10 * time.Minute)
		defer tick.Stop()
		warned := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				degraded := buf.IsDegraded()
				if time.Since(last) >= auditCompactEvery || degraded {
					compact()
					last = time.Now()
				}
				if still := buf.IsDegraded(); still && !warned && log != nil {
					log.Log(logger.Warn, "audit log is over 80%% of auditMaxDiskBytes; administrative actions are refused until it shrinks (raise auditMaxDiskBytes or lower auditRetentionDays)")
					warned = true
				} else if !still {
					warned = false
				}
			}
		}
	}()

	return func() {
		cancel()
		<-done
		_ = buf.Close()
	}, nil
}

// EmitSystemAudit appends an entry for something the recorder did on
// its own (no person or AI behind it) from outside this package, e.g.
// the disk-full cleanup in the retention manager.
func EmitSystemAudit(action, resourceKind, resourceID string, attrs map[string]string) {
	_, _ = defaultAuditChain().Append(defs.AuditLogEntryInput{
		ActorKind:    defs.AuditActorKindSystem,
		Action:       action,
		Outcome:      defs.AuditOutcomeSuccess,
		ResourceKind: resourceKind,
		ResourceID:   resourceID,
		Attributes:   attrs,
	}, "", "")
}

// auditEntriesBetween returns the entries that occurred in [from, to],
// oldest first. A zero bound is open. With the durable log installed
// it reads the whole log on disk; otherwise only what the in-memory
// ring still holds.
func auditEntriesBetween(from, to time.Time) ([]defs.AuditLogEntry, error) {
	in := func(e *defs.AuditLogEntry) bool {
		return (from.IsZero() || !e.OccurredAt.Before(from)) && (to.IsZero() || !e.OccurredAt.After(to))
	}
	sink := defaultAuditSink()
	if disk, ok := sink.(*AuditDiskBuffer); ok {
		var out []defs.AuditLogEntry
		err := disk.Scan(func(e defs.AuditLogEntry) bool {
			if in(&e) {
				out = append(out, e)
			}
			return true
		})
		return out, err
	}
	all := sink.Snapshot()
	out := all[:0]
	for i := range all {
		if in(&all[i]) {
			out = append(out, all[i])
		}
	}
	return out, nil
}
