package worker

// turnMachine decides, from one speech probability per window, when a
// person started to speak and when they have finished their turn. It
// knows nothing of sound or models: windows are numbered from 0 since
// the last reset, and what it returns names windows by number.
type turnMachine struct {
	// The fixed times, in windows.
	minSpeechW, preRollW, aheadW, endW, maxW int

	// n is how many windows were fed since the last reset.
	n int64
	// voiced: the last window counted as speech.
	voiced bool
	// speaking: an utterance is going on.
	speaking bool
	// run counts the windows of speech in a row while no utterance is
	// going on.
	run int
	// floor is the first window an utterance may start at: nothing
	// from before a reset or from the utterance before is heard twice.
	floor int64

	// Of the utterance going on:
	start  int64 // its first window, pre-roll included
	spoken int64 // the window after the last one with speech
	silent int   // windows of silence since
	// aheadTo is the end of the stretch given out for early
	// transcription in this pause; 0 when none was.
	aheadTo int64
}

// turnEventKind says what a turnEvent tells.
type turnEventKind int

const (
	// turnSpeechStart: someone started to speak. from is the first
	// window of the utterance (pre-roll included) and spoken the first
	// window with speech.
	turnSpeechStart turnEventKind = iota + 1
	// turnAhead: there is a pause. Windows [from, to) should be
	// transcribed now, in case the person has finished.
	turnAhead
	// turnResumed: they went on speaking; what turnAhead started is
	// thrown away.
	turnResumed
	// turnFinal: the turn has ended. Windows [from, to) are what was
	// said, and spoken is the window after the last one with speech.
	// When a turnAhead of the same windows is under way, its result is
	// the final.
	turnFinal
)

type turnEvent struct {
	kind     turnEventKind
	from, to int64
	spoken   int64
}

func newTurnMachine() *turnMachine {
	return &turnMachine{
		minSpeechW: windowsFor(minSpeech),
		preRollW:   windowsFor(preRoll),
		aheadW:     windowsFor(aheadSilence),
		endW:       windowsFor(endSilence),
		maxW:       windowsFor(maxUtterance),
	}
}

// reset forgets everything; the next window is number 0.
func (m *turnMachine) reset() {
	*m = turnMachine{
		minSpeechW: m.minSpeechW, preRollW: m.preRollW, aheadW: m.aheadW, endW: m.endW, maxW: m.maxW,
	}
}

// keep is the first window whose sound may still be needed.
func (m *turnMachine) keep() int64 {
	if m.speaking {
		return m.start
	}
	k := m.n - int64(m.run) - int64(m.preRollW)
	if k < m.floor {
		k = m.floor
	}
	return k
}

// feed takes the probability of the next window and returns what
// follows from it, in order.
func (m *turnMachine) feed(p float32) []turnEvent {
	i := m.n
	m.n++
	// Between the two thresholds a window is what the last one was.
	m.voiced = p >= speechOn || (m.voiced && p >= speechOff)

	if !m.speaking {
		if !m.voiced {
			m.run = 0
			return nil
		}
		m.run++
		if m.run < m.minSpeechW {
			return nil
		}
		first := i + 1 - int64(m.run)
		m.speaking = true
		m.start = first - int64(m.preRollW)
		if m.start < m.floor {
			m.start = m.floor
		}
		m.spoken, m.silent, m.aheadTo, m.run = i+1, 0, 0, 0
		return []turnEvent{{kind: turnSpeechStart, from: m.start, spoken: first}}
	}

	var out []turnEvent
	if m.voiced {
		if m.aheadTo != 0 {
			m.aheadTo = 0
			out = append(out, turnEvent{kind: turnResumed})
		}
		m.silent = 0
		m.spoken = i + 1
	} else {
		m.silent++
		if m.silent >= m.aheadW && m.aheadTo == 0 {
			m.aheadTo = i + 1
			out = append(out, turnEvent{kind: turnAhead, from: m.start, to: m.aheadTo})
		}
		if m.silent >= m.endW {
			out = append(out, turnEvent{kind: turnFinal, from: m.start, to: m.aheadTo, spoken: m.spoken})
			m.end(i + 1)
			return out
		}
	}
	if i+1-m.start >= int64(m.maxW) {
		// Too long: it is cut here, and whatever follows is a new
		// utterance.
		out = append(out, turnEvent{kind: turnFinal, from: m.start, to: i + 1, spoken: m.spoken})
		m.end(i + 1)
	}
	return out
}

// end closes the utterance; next is the first window after it.
func (m *turnMachine) end(next int64) {
	m.speaking = false
	m.run, m.silent, m.aheadTo = 0, 0, 0
	m.floor = next
}
