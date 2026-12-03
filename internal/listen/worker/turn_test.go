package worker

import (
	"reflect"
	"testing"
	"time"
)

// The fixed times in windows of 32 ms.
func TestTurnConstants(t *testing.T) {
	if sampleRate != 16000 || vadWindow != 512 || vadContext != 64 || windowTime != 32*time.Millisecond {
		t.Fatal("the window is not 512 samples of 16 kHz sound")
	}
	if speechOn != 0.5 || speechOff != 0.35 || tokensPerSecond != 15 || threads != 2 {
		t.Fatal("a fixed value changed")
	}
	m := newTurnMachine()
	got := []int{m.minSpeechW, m.preRollW, m.aheadW, m.endW, m.maxW}
	// 250 ms, 320 ms, 320 ms, 700 ms and 20 s, rounded up to windows.
	want := []int{8, 10, 10, 22, 625}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("in windows: %v, want %v", got, want)
	}
}

// row feeds n windows of probability p and returns what came of them.
func row(m *turnMachine, n int, p float32) []turnEvent {
	var out []turnEvent
	for i := 0; i < n; i++ {
		out = append(out, m.feed(p)...)
	}
	return out
}

func wantEvents(t *testing.T, what string, got []turnEvent, want ...turnEvent) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: %+v, want %+v", what, got, want)
	}
}

func TestTurnShortBurstIsIgnored(t *testing.T) {
	m := newTurnMachine()
	wantEvents(t, "silence", row(m, 50, 0.01))
	// 7 windows (224 ms) are less than minSpeech.
	wantEvents(t, "a short burst", row(m, 7, 0.9))
	wantEvents(t, "the silence after it", row(m, 100, 0.01))
	// Two bursts with a gap do not add up.
	wantEvents(t, "another", row(m, 5, 0.9))
	wantEvents(t, "a gap", row(m, 1, 0.1))
	wantEvents(t, "and another", row(m, 5, 0.9))
	wantEvents(t, "silence", row(m, 30, 0.1))
	if m.speaking {
		t.Fatal("it thinks someone is speaking")
	}
}

func TestTurnUtteranceWithPreRollAheadAndFinal(t *testing.T) {
	m := newTurnMachine()
	row(m, 100, 0.01) // windows 0..99
	// Speech from window 100. It is noticed after 8 windows, and the
	// utterance starts 10 windows before the first one with speech.
	wantEvents(t, "before minSpeech", row(m, 7, 0.9))
	wantEvents(t, "at minSpeech", row(m, 1, 0.9), turnEvent{kind: turnSpeechStart, from: 90, spoken: 100})
	wantEvents(t, "more speech", row(m, 42, 0.9)) // speech is windows 100..149
	if m.keep() != 90 {
		t.Fatalf("it keeps sound from window %d, want 90", m.keep())
	}
	// Silence from window 150: after 10 windows transcription starts
	// early, on everything up to then.
	wantEvents(t, "a short pause", row(m, 9, 0.01))
	wantEvents(t, "at aheadSilence", row(m, 1, 0.01), turnEvent{kind: turnAhead, from: 90, to: 160})
	wantEvents(t, "a longer pause", row(m, 11, 0.01))
	// After 22 windows the turn has ended, on the same stretch.
	wantEvents(t, "at endSilence", row(m, 1, 0.01), turnEvent{kind: turnFinal, from: 90, to: 160, spoken: 150})
	if m.speaking {
		t.Fatal("it thinks someone is still speaking")
	}
	wantEvents(t, "silence after", row(m, 100, 0.01))
	if m.keep() != m.n-10 {
		t.Fatalf("in silence it keeps from window %d of %d", m.keep(), m.n)
	}
}

func TestTurnAheadIsThrownAwayWhenSpeechResumes(t *testing.T) {
	m := newTurnMachine()
	wantEvents(t, "speech at once", row(m, 8, 0.9), turnEvent{kind: turnSpeechStart, from: 0, spoken: 0})
	row(m, 12, 0.9) // speech is windows 0..19
	wantEvents(t, "a pause", row(m, 10, 0.1), turnEvent{kind: turnAhead, from: 0, to: 30})
	wantEvents(t, "still the pause", row(m, 5, 0.1))
	// They go on before endSilence.
	wantEvents(t, "speech again", row(m, 1, 0.8), turnEvent{kind: turnResumed})
	wantEvents(t, "more", row(m, 20, 0.8)) // speech until window 55
	// The next pause starts a new early transcription, of all of it.
	wantEvents(t, "the second pause", row(m, 10, 0.1), turnEvent{kind: turnAhead, from: 0, to: 66})
	wantEvents(t, "the end", row(m, 12, 0.1), turnEvent{kind: turnFinal, from: 0, to: 66, spoken: 56})
}

// Between the two thresholds a window is what the one before was.
func TestTurnThresholds(t *testing.T) {
	m := newTurnMachine()
	// 0.4 alone never starts speech.
	wantEvents(t, "below speechOn", row(m, 50, 0.4))
	// Exactly speechOn does.
	ev := row(m, 8, speechOn)
	wantEvents(t, "at speechOn", ev, turnEvent{kind: turnSpeechStart, from: 40, spoken: 50})
	// 0.4 keeps it going: no pause is seen.
	wantEvents(t, "between the two", row(m, 40, 0.4))
	// Exactly speechOff is not yet silence.
	wantEvents(t, "at speechOff", row(m, 40, speechOff))
	// Below it is, and 0.4 after that does not bring speech back.
	wantEvents(t, "below speechOff", row(m, 9, 0.34))
	ev = row(m, 13, 0.4)
	wantEvents(t, "the pause goes on", ev,
		turnEvent{kind: turnAhead, from: 40, to: 148},
		turnEvent{kind: turnFinal, from: 40, to: 148, spoken: 138})
}

func TestTurnForcedEndAtMaxUtterance(t *testing.T) {
	m := newTurnMachine()
	row(m, 20, 0.01)
	wantEvents(t, "speech", row(m, 8, 0.9), turnEvent{kind: turnSpeechStart, from: 10, spoken: 20})
	// The utterance started at window 10; it is cut when it is 625
	// windows long, at window 634.
	wantEvents(t, "a long speech", row(m, 634-28, 0.9))
	wantEvents(t, "at maxUtterance", row(m, 1, 0.9), turnEvent{kind: turnFinal, from: 10, to: 635, spoken: 635})
	// They are still speaking: what follows is a new utterance that
	// starts where the last one was cut, not before.
	wantEvents(t, "going on", row(m, 7, 0.9))
	wantEvents(t, "a new utterance", row(m, 1, 0.9), turnEvent{kind: turnSpeechStart, from: 635, spoken: 635})

	// Cut in the middle of a pause that was being transcribed early:
	// the final is on another stretch than the early one.
	m = newTurnMachine()
	row(m, 8, 0.9)
	row(m, 625-8-15, 0.9)
	wantEvents(t, "a pause near the limit", row(m, 14, 0.1), turnEvent{kind: turnAhead, from: 0, to: 620})
	wantEvents(t, "cut in the pause", row(m, 1, 0.1), turnEvent{kind: turnFinal, from: 0, to: 625, spoken: 610})
}

func TestTurnResetStartsAfresh(t *testing.T) {
	m := newTurnMachine()
	row(m, 30, 0.01)
	row(m, 20, 0.9)
	row(m, 12, 0.1) // in a pause, with an early transcription under way
	if !m.speaking || m.aheadTo == 0 {
		t.Fatal("the test did not get into a pause")
	}
	m.reset()
	if m.speaking || m.n != 0 || m.keep() != 0 || m.aheadTo != 0 || m.voiced {
		t.Fatalf("after a reset: %+v", m)
	}
	if m.minSpeechW != 8 || m.endW != 22 {
		t.Fatal("a reset lost the fixed times")
	}
	// Nothing of the old utterance comes back: silence gives nothing,
	// and new speech starts at the new window 0.
	wantEvents(t, "silence after a reset", row(m, 30, 0.1))
	m.reset()
	wantEvents(t, "speech after a reset", row(m, 8, 0.9), turnEvent{kind: turnSpeechStart, from: 0, spoken: 0})
}
