package ai

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Toolbox runs the tools a conversation may use.
type Toolbox interface {
	Call(ctx context.Context, call ToolCall) ToolResult
}

// EventKind says what an Event carries.
type EventKind string

// The events a run reports while it works.
const (
	// EventText is a piece of the answer as it is written.
	EventText EventKind = "text"
	// EventToolStarted and EventToolFinished bracket one tool call.
	EventToolStarted  EventKind = "tool_started"
	EventToolFinished EventKind = "tool_finished"
)

// Event is one thing that happened during a run.
type Event struct {
	Kind EventKind
	Text string
	Call *ToolCall
	// Result is set on EventToolFinished.
	Result *ToolResult
}

// Ended says why a run stopped.
type Ended string

// Why a run stopped.
const (
	EndedAnswered Ended = "answered"
	// EndedSteps: the model kept asking for tools after it was told
	// to answer. The conversation cannot be continued.
	EndedSteps Ended = "steps"
	// EndedRefused: the provider declined to answer.
	EndedRefused Ended = "refused"
	// EndedTruncated: the reply hit the output limit.
	EndedTruncated Ended = "truncated"
)

// MaxToolRounds is how many times in one run the model may ask for
// tools, unless RunConfig.MaxRounds says otherwise. After that it is told to answer with what it has, and if it
// asks again the run stops. It stops a loop that never finishes.
const MaxToolRounds = 24

// Steps is told of each step of a run once it has happened and before
// the next one begins. An error from it stops the run: nothing is done
// that could not be written down first.
type Steps interface {
	// Replied: a complete reply arrived. final: it ends the run.
	Replied(ctx context.Context, turn *Turn, final bool) error
	// ToolStarted: the call is about to run. It runs only if this returns nil.
	ToolStarted(ctx context.Context, call ToolCall) error
	// ToolFinished: the call has its result. ran is false for a call
	// that was answered without running (the step limit).
	ToolFinished(ctx context.Context, call ToolCall, res *ToolResult, ran bool) error
}

// Pending is what a run is about to send when it asks whether the
// conversation should be replaced by a shorter one.
type Pending struct {
	// Calls and Results are the tool round about to be answered; empty
	// when the run is about to send the user message or to continue.
	// Refit may change Results (leave pictures out).
	Calls   []ToolCall
	Results []ToolResult
	// LastUsage is what the newest reply consumed; zero before the first.
	LastUsage Usage
	// Refused is nil when the run asks before a round, and the
	// provider's refusal (ErrContextTooLong or ErrRequestTooLarge)
	// when it asks because a request was just refused.
	Refused error
}

// Together is implemented by a toolbox some of whose tools may run at
// the same time as each other.
type Together interface{ Together(call ToolCall) bool }

// RunConfig sets up one run.
type RunConfig struct {
	OnEvent func(Event)
	// Images are JPEG pictures sent with the user message.
	Images [][]byte
	// MaxRounds is how many tool rounds the run may take; 0 means MaxToolRounds.
	MaxRounds int
	// Resume: the conversation was built with a history that already
	// holds what is to be answered. The run starts with Continue and
	// userText and Images are not sent.
	Resume bool
	Steps  Steps
	// Refit is asked before each tool round is answered (Refused nil),
	// and again when the provider refuses a request as too long or too
	// large. It returns nil to go on as before, or a conversation that
	// already holds everything sent so far except p.Results. An error
	// stops the run.
	Refit func(ctx context.Context, p *Pending) (Conversation, error)
}

// RunResult is the outcome of one run.
type RunResult struct {
	Text  string
	Usage Usage
	// Model is the model that gave the last reply.
	Model     string
	ToolCalls int
	Ended     Ended
	// ToolLimit is true when the model reached the round limit.
	ToolLimit bool
	// LastUsage is what the newest reply consumed.
	LastUsage Usage
}

// ToolLimitNotice answers a call that was not run because the run had
// used its tool rounds.
const ToolLimitNotice = "Tool limit for this question reached. Do not call more tools; answer now with what you have, and say what you could not check."

// RetryWaits are the pauses before a request that failed with
// ErrTemporary is made again. Three tries more, then the run fails.
var RetryWaits = []time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Second}

// MaxRefits is how many times one run may have its conversation replaced.
const MaxRefits = 8

// run is the state of one Run.
type run struct {
	cfg   RunConfig
	conv  Conversation
	tools Toolbox
	res   *RunResult
	// refits is how often the conversation was replaced.
	refits int
	// mu keeps OnEvent and Steps from being called by two goroutines
	// at once while tools run at the same time.
	mu sync.Mutex
}

func (r *run) emit(e Event) {
	if r.cfg.OnEvent == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg.OnEvent(e)
}

// refit asks whether the conversation should be replaced. It reports
// whether it was; p.Results is then what is to be sent.
func (r *run) refit(ctx context.Context, p *Pending) (bool, error) {
	if r.cfg.Refit == nil || r.refits >= MaxRefits {
		return false, nil
	}
	conv, err := r.cfg.Refit(ctx, p)
	if err != nil {
		return false, err
	}
	if conv == nil {
		return false, nil
	}
	r.conv = conv
	r.refits++
	return true, nil
}

// request makes one request and sees it through a refusal for size and
// a failure that may pass. first is the request as it is made the
// first time; p says what it carries.
func (r *run) request(
	ctx context.Context, p *Pending, first func(conv Conversation, onText func(string)) (*Turn, error),
) (*Turn, error) {
	send := first
	again := func(conv Conversation, onText func(string)) (*Turn, error) {
		return conv.Continue(ctx, onText)
	}
	retries := 0
	for {
		streamed := false
		turn, err := send(r.conv, func(delta string) {
			if delta != "" {
				streamed = true
			}
			r.emit(Event{Kind: EventText, Text: delta})
		})
		if err == nil {
			return turn, nil
		}
		if errors.Is(err, ErrContextTooLong) || errors.Is(err, ErrRequestTooLarge) {
			p.Refused = err
			replaced, rerr := r.refit(ctx, p)
			if rerr != nil {
				return nil, rerr
			}
			if !replaced {
				return nil, err
			}
			// The new conversation holds everything but the results.
			if len(p.Calls) > 0 {
				calls, results := p.Calls, p.Results
				send = func(conv Conversation, onText func(string)) (*Turn, error) {
					return conv.SendToolResults(ctx, calls, results, onText)
				}
			} else {
				send = again
			}
			continue
		}
		if errors.Is(err, ErrTemporary) && !streamed && ctx.Err() == nil && retries < len(RetryWaits) {
			timer := time.NewTimer(RetryWaits[retries])
			retries++
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			// The failed send left its message in the history.
			send = again
			continue
		}
		return nil, err
	}
}

// runCalls runs the calls of one reply and returns their results in
// the same order. Calls run one at a time, except that neighbours the
// toolbox allows together run at the same time.
func (r *run) runCalls(ctx context.Context, calls []ToolCall) ([]ToolResult, error) {
	results := make([]ToolResult, len(calls))
	together, _ := r.tools.(Together)
	for i := 0; i < len(calls); {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		if r.res.ToolLimit {
			results[i] = ToolResult{IsError: true, Text: ToolLimitNotice}
			if r.cfg.Steps != nil {
				r.mu.Lock()
				err := r.cfg.Steps.ToolFinished(ctx, calls[i], &results[i], false)
				r.mu.Unlock()
				if err != nil {
					return results, err
				}
			}
			i++
			continue
		}
		end := i + 1
		if together != nil && together.Together(calls[i]) {
			for end < len(calls) && together.Together(calls[end]) {
				end++
			}
		}
		// Every call of the group is written down as started before
		// any of them runs.
		for j := i; j < end; j++ {
			if r.cfg.Steps != nil {
				r.mu.Lock()
				err := r.cfg.Steps.ToolStarted(ctx, calls[j])
				r.mu.Unlock()
				if err != nil {
					return results, err
				}
			}
			call := calls[j]
			r.emit(Event{Kind: EventToolStarted, Call: &call})
		}
		var failed error
		var failedMu sync.Mutex
		one := func(j int) {
			call := calls[j]
			results[j] = r.tools.Call(ctx, call)
			var err error
			if r.cfg.Steps != nil {
				r.mu.Lock()
				err = r.cfg.Steps.ToolFinished(ctx, call, &results[j], true)
				r.mu.Unlock()
			}
			r.emit(Event{Kind: EventToolFinished, Call: &call, Result: &results[j]})
			if err != nil {
				failedMu.Lock()
				if failed == nil {
					failed = err
				}
				failedMu.Unlock()
			}
		}
		if end-i == 1 {
			one(i)
		} else {
			var wg sync.WaitGroup
			// A tool that panics does so on the goroutine of the run,
			// where the caller can catch it.
			var panicked any
			for j := i; j < end; j++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() {
						if v := recover(); v != nil {
							failedMu.Lock()
							if panicked == nil {
								panicked = v
							}
							failedMu.Unlock()
						}
					}()
					one(j)
				}()
			}
			wg.Wait()
			if panicked != nil {
				panic(panicked)
			}
		}
		r.res.ToolCalls += end - i
		if failed != nil {
			return results, failed
		}
		i = end
	}
	return results, nil
}

// Run sends one user message and works the conversation until the
// model answers: it runs the tools the model asks for and feeds the
// results back.
func Run(ctx context.Context, conv Conversation, tools Toolbox, userText string, cfg RunConfig) (*RunResult, error) {
	res := &RunResult{}
	r := &run{cfg: cfg, conv: conv, tools: tools, res: res}
	maxRounds := cfg.MaxRounds
	if maxRounds <= 0 {
		maxRounds = MaxToolRounds
	}
	replied := func(turn *Turn, final bool) error {
		if cfg.Steps == nil {
			return nil
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return cfg.Steps.Replied(ctx, turn, final)
	}

	turn, err := r.request(ctx, &Pending{}, func(conv Conversation, onText func(string)) (*Turn, error) {
		switch {
		case cfg.Resume:
			return conv.Continue(ctx, onText)
		case len(cfg.Images) > 0:
			return conv.SendUserImages(ctx, userText, cfg.Images, onText)
		}
		return conv.SendUser(ctx, userText, onText)
	})
	rounds := 0
	for {
		if err != nil {
			return res, err
		}
		if turn.Stop != StopToolUse {
			// Calls of a reply that was cut off or declined are not run.
			turn.ToolCalls = nil
		}
		res.Usage.Add(turn.Usage)
		res.LastUsage = turn.Usage
		res.Model = turn.Model
		res.Text += turn.Text

		ended := Ended("")
		switch turn.Stop {
		case StopRefusal:
			ended = EndedRefused
		case StopMaxTokens:
			ended = EndedTruncated
		case StopEnd:
			ended = EndedAnswered
		}
		if ended != "" {
			if err := replied(turn, true); err != nil {
				return res, err
			}
			res.Ended = ended
			return res, nil
		}
		if turn.Stop == StopPause {
			turn, err = r.request(ctx, &Pending{LastUsage: res.LastUsage},
				func(conv Conversation, onText func(string)) (*Turn, error) { return conv.Continue(ctx, onText) })
			continue
		}

		// StopToolUse.
		rounds++
		if err := replied(turn, false); err != nil {
			return res, err
		}
		if rounds > maxRounds+1 {
			// It was told to answer and asked for tools again.
			res.Ended = EndedSteps
			return res, nil
		}
		res.ToolLimit = rounds > maxRounds
		calls := turn.ToolCalls
		results, callErr := r.runCalls(ctx, calls)
		if callErr != nil {
			return res, callErr
		}
		if res.Text != "" {
			res.Text += "\n\n"
			r.emit(Event{Kind: EventText, Text: "\n\n"})
		}
		p := &Pending{Calls: calls, Results: results, LastUsage: res.LastUsage}
		if _, err := r.refit(ctx, p); err != nil {
			return res, err
		}
		turn, err = r.request(ctx, p, func(conv Conversation, onText func(string)) (*Turn, error) {
			return conv.SendToolResults(ctx, p.Calls, p.Results, onText)
		})
	}
}
