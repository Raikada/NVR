package api //nolint:revive

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
)

// appendAt writes a hand-stamped entry so a test controls when it was
// recorded (the chain stamps "now").
func appendAt(t *testing.T, b *AuditDiskBuffer, prev string, at time.Time, in defs.AuditLogEntryInput, id string) string {
	t.Helper()
	e := defs.AuditLogEntry{
		ID: id, OccurredAt: at, RecordedAt: at,
		EmitterKind: defs.AuditEmitterKindRecordingServer,
		ActorKind:   in.ActorKind, ActorID: in.ActorID,
		Action: in.Action, Outcome: in.Outcome,
		ResourceKind: in.ResourceKind, ResourceID: in.ResourceID,
		SourceIP: in.SourceIP, Attributes: in.Attributes,
		PrevHash: prev,
	}
	h, err := defs.ComputeAuditEntryHash(e)
	require.NoError(t, err)
	e.EntryHash = h
	b.Append(e)
	return h
}

// withDiskAudit installs a fresh disk-backed audit log for one test.
func withDiskAudit(t *testing.T) *AuditDiskBuffer {
	t.Helper()
	defaultAuditBuffer().Clear()
	defaultAuditChain().resetForTests()
	b, err := OpenAuditDiskBuffer(AuditDiskBufferOptions{Dir: t.TempDir()})
	require.NoError(t, err)
	installAuditDiskSink(b)
	t.Cleanup(func() {
		uninstallAuditDiskSink()
		_ = b.Close()
		defaultAuditBuffer().Clear()
		defaultAuditChain().resetForTests()
	})
	return b
}

// A compacted log must open again after a restart, and the chain must
// continue from its head: before the anchor file, the first surviving
// record's non-zero prev_hash read as corruption.
func TestAuditDiskBuffer_ReopensAfterCompaction(t *testing.T) {
	dir := t.TempDir()
	b, err := OpenAuditDiskBuffer(AuditDiskBufferOptions{Dir: dir, RetentionDays: 7})
	require.NoError(t, err)

	now := time.Now().UTC()
	prev := defs.ZeroPrevHash
	in := defs.AuditLogEntryInput{ActorKind: defs.AuditActorKindSystem, Action: "x", Outcome: defs.AuditOutcomeSuccess, ResourceKind: "camera"}
	for i, at := range []time.Time{now.Add(-30 * 24 * time.Hour), now.Add(-29 * 24 * time.Hour), now, now} {
		prev = appendAt(t, b, prev, at, in, string(rune('a'+i)))
	}
	require.NoError(t, b.Compact(now))
	require.Equal(t, 2, b.Len())
	head := b.HeadHashOnDisk()
	require.NoError(t, b.Close())

	b2, err := OpenAuditDiskBuffer(AuditDiskBufferOptions{Dir: dir, RetentionDays: 7})
	require.NoError(t, err, "a compacted log is not a corrupt log")
	require.Equal(t, 2, b2.Len())
	require.Equal(t, head, b2.HeadHashOnDisk())

	// Compacting everything away must not send the chain back to zero.
	require.NoError(t, b2.Compact(now.Add(60*24*time.Hour)))
	require.Equal(t, 0, b2.Len())
	require.NoError(t, b2.Close())
	b3, err := OpenAuditDiskBuffer(AuditDiskBufferOptions{Dir: dir, RetentionDays: 7})
	require.NoError(t, err)
	defer b3.Close()
	require.Equal(t, head, b3.HeadHashOnDisk(), "an emptied log keeps its chain head")
}

// A log whose head was cut off by hand (not by compaction) is still
// caught: the anchor names the only first link it accepts.
func TestAuditDiskBuffer_TruncatedHeadIsCorrupt(t *testing.T) {
	dir := t.TempDir()
	b, err := OpenAuditDiskBuffer(AuditDiskBufferOptions{Dir: dir})
	require.NoError(t, err)
	now := time.Now().UTC()
	in := defs.AuditLogEntryInput{ActorKind: defs.AuditActorKindSystem, Action: "x", Outcome: defs.AuditOutcomeSuccess, ResourceKind: "camera"}
	prev := appendAt(t, b, defs.ZeroPrevHash, now, in, "a")
	firstLen := b.DiskSize()
	appendAt(t, b, prev, now, in, "b")
	require.NoError(t, b.Close())

	logPath := filepath.Join(dir, auditDiskLogFilename)
	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(logPath, raw[firstLen:], 0o600))

	_, err = OpenAuditDiskBuffer(AuditDiskBufferOptions{Dir: dir})
	require.ErrorIs(t, err, ErrAuditChainCorrupt)
}

func TestOpenDurableAudit_SetsCorruptLogAsideAndSaysSo(t *testing.T) {
	defaultAuditBuffer().Clear()
	defaultAuditChain().resetForTests()
	t.Cleanup(func() {
		uninstallAuditDiskSink()
		defaultAuditBuffer().Clear()
		defaultAuditChain().resetForTests()
	})
	dir := t.TempDir()
	// Four bytes claiming a 1 GiB record: not a log this code wrote.
	require.NoError(t, os.WriteFile(filepath.Join(dir, auditDiskLogFilename), []byte{0x40, 0, 0, 0, 1, 2, 3}, 0o600))

	stop, err := OpenDurableAudit(dir, 0, 0, nil)
	require.NoError(t, err, "a bad audit log must not stop the recorder from starting")
	defer stop()

	entries := defaultAuditSink().Snapshot()
	require.Len(t, entries, 1)
	require.Equal(t, "audit.chain_reset", entries[0].Action)
	require.Equal(t, defs.AuditOutcomeFailure, entries[0].Outcome)
	_, err = os.Stat(filepath.Join(dir, entries[0].Attributes["set_aside"]))
	require.NoError(t, err, "the bad log is kept, not deleted")
}

func TestVerifyAuditChain_FindsAnEditedEntry(t *testing.T) {
	b := withDiskAudit(t)
	for i := 0; i < 5; i++ {
		_, err := defaultAuditChain().Append(defs.AuditLogEntryInput{
			ActorKind: defs.AuditActorKindLocalUser, ActorID: "u1", Action: "camera.rebooted",
			Outcome: defs.AuditOutcomeSuccess, ResourceKind: "camera", ResourceID: "front",
		}, "", "")
		require.NoError(t, err)
	}
	res, err := verifyAuditChain(time.Time{}, time.Time{})
	require.NoError(t, err)
	require.True(t, res.Intact)
	require.True(t, res.Durable)
	require.Equal(t, 5, res.EntriesChecked)

	// Change one byte of the third entry's resource id on disk.
	third := b.Snapshot()[2]
	raw, err := os.ReadFile(b.path)
	require.NoError(t, err)
	canon, err := defs.CanonicalJSONAuditLogEntry(third)
	require.NoError(t, err)
	at := indexOf(raw, canon)
	require.GreaterOrEqual(t, at, 0)
	edited := indexOf(raw[at:], []byte(`"front"`))
	require.GreaterOrEqual(t, edited, 0)
	raw[at+edited+1] = 'F'
	require.NoError(t, os.WriteFile(b.path, raw, 0o600))

	res, err = verifyAuditChain(time.Time{}, time.Time{})
	require.NoError(t, err)
	require.False(t, res.Intact)
	require.Equal(t, third.ID, res.BreakAtID)
}

func indexOf(hay, needle []byte) int {
	for i := 0; i+len(needle) <= len(hay); i++ {
		if string(hay[i:i+len(needle)]) == string(needle) {
			return i
		}
	}
	return -1
}

func TestViewTracker_FoldsRequestsIntoSessions(t *testing.T) {
	var got []defs.AuditLogEntryInput
	tr := newViewTracker(func(in defs.AuditLogEntryInput) { got = append(got, in) })
	clock := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return clock }
	t.Cleanup(tr.Flush)

	foot := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	watch := func(camera string, from time.Time) {
		tr.Observe(viewObservation{
			Action: auditActionRecordingViewed, ActorKind: defs.AuditActorKindLocalUser, ActorID: "u1",
			SourceIP: "192.0.2.7", Camera: camera, Source: "playback", From: from, To: from.Add(15 * time.Second),
		})
	}

	// The first request is logged at once: someone started watching.
	watch("driveway", foot)
	require.Len(t, got, 1)
	require.Equal(t, "recording.viewed", got[0].Action)
	require.Equal(t, "driveway", got[0].ResourceID)
	require.Equal(t, "2026-12-01T09:00:00Z", got[0].Attributes["from"])
	require.Equal(t, "2026-12-01T09:00:15Z", got[0].Attributes["to"])

	// Five minutes of windows every 15 seconds add nothing more...
	for i := 1; i <= 20; i++ {
		clock = clock.Add(15 * time.Second)
		watch("driveway", foot.Add(time.Duration(i)*15*time.Second))
	}
	require.Len(t, got, 1)

	// ...another camera is its own session...
	watch("porch", foot)
	require.Len(t, got, 2)

	// ...and past ten minutes the continuing session is logged again,
	// with the whole range seen since the first entry.
	for i := 21; i <= 41; i++ {
		clock = clock.Add(15 * time.Second)
		watch("driveway", foot.Add(time.Duration(i)*15*time.Second))
	}
	require.Len(t, got, 3)
	require.Equal(t, "2026-12-01T09:00:15Z", got[2].Attributes["from"])
	require.Equal(t, "40", got[2].Attributes["requests"])

	// When watching stops, what was not yet said is said.
	clock = clock.Add(15 * time.Second)
	watch("driveway", foot.Add(time.Hour))
	clock = clock.Add(viewIdleAfter + time.Second)
	tr.sweep()
	// Driveway had two requests not yet logged; porch had none, so its
	// session ends without another entry.
	require.Len(t, got, 4)
	require.Equal(t, "driveway", got[3].ResourceID)
	require.Equal(t, "2", got[3].Attributes["requests"])
	require.Equal(t, "2026-12-01T10:00:15Z", got[3].Attributes["to"])
}

func TestAuditAnomalies_FlagsFirstsAndBursts(t *testing.T) {
	b := withDiskAudit(t)
	now := time.Now().UTC()
	prev := defs.ZeroPrevHash
	n := 0
	add := func(at time.Time, in defs.AuditLogEntryInput) {
		n++
		prev = appendAt(t, b, prev, at, in, "e"+time.Duration(n).String())
	}
	login := func(ip string) defs.AuditLogEntryInput {
		return defs.AuditLogEntryInput{ActorKind: defs.AuditActorKindLocalUser, ActorID: "u1",
			Action: "auth.session_started", Outcome: defs.AuditOutcomeSuccess, ResourceKind: "session", SourceIP: ip}
	}
	fail := func(ip string) defs.AuditLogEntryInput {
		return defs.AuditLogEntryInput{ActorKind: defs.AuditActorKindUnauthenticated,
			Action: "auth.failed_login", Outcome: defs.AuditOutcomeFailure, ResourceKind: "session", SourceIP: ip}
	}

	// Baseline: twelve sign-ins from home over the last weeks.
	for d := 14; d >= 3; d-- {
		add(now.Add(-time.Duration(d)*24*time.Hour), login("192.168.1.20:51000"))
	}
	from := now.Add(-24 * time.Hour)

	// Window: the usual address on a new port (not new), a new address,
	// six failures in a minute from a third, and a retention change
	// followed by a deletion.
	add(now.Add(-20*time.Hour), login("192.168.1.20:60123"))
	add(now.Add(-19*time.Hour), login("203.0.113.9:4000"))
	for i := 0; i < 6; i++ {
		add(now.Add(-18*time.Hour+time.Duration(i)*10*time.Second), fail("198.51.100.4:1"))
	}
	add(now.Add(-10*time.Hour), defs.AuditLogEntryInput{ActorKind: defs.AuditActorKindLocalUser, ActorID: "u1",
		Action: "config.applied", Outcome: defs.AuditOutcomeSuccess, ResourceKind: "recording_policy", ResourceID: "p1"})
	add(now.Add(-9*time.Hour), defs.AuditLogEntryInput{ActorKind: defs.AuditActorKindLocalUser, ActorID: "u1",
		Action: "recording.delete", Outcome: defs.AuditOutcomeSuccess, ResourceKind: "recording", ResourceID: "r1"})

	a := &API{}
	res, err := a.auditAnomalies(t.Context(), from, now)
	require.NoError(t, err)

	kinds := map[defs.AuditAnomalyKind]int{}
	for _, it := range res.Items {
		kinds[it.Kind]++
	}
	require.Equal(t, 1, kinds[defs.AuditAnomalyNewIP], "%+v", res.Items)
	require.Equal(t, 1, kinds[defs.AuditAnomalyFailureBurst], "%+v", res.Items)
	require.Equal(t, 1, kinds[defs.AuditAnomalyRetentionThenRemoval], "%+v", res.Items)
	for _, it := range res.Items {
		if it.Kind == defs.AuditAnomalyNewIP {
			require.Equal(t, "203.0.113.9", it.SourceIP)
		}
		if it.Kind == defs.AuditAnomalyFailureBurst {
			require.Equal(t, 6, it.Count)
		}
	}

	sum, err := auditSummary(from, now)
	require.NoError(t, err)
	require.Equal(t, 10, sum.Total)
	require.Equal(t, "auth.failed_login", sum.ByAction[0].Key)
	require.Equal(t, 6, sum.ByAction[0].Count)
	require.Zero(t, sum.ByAction[0].BaselinePerDay)
}
