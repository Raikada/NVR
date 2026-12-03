package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testError struct{ s string }

func (e *testError) Error() string { return e.s }

// errorsIsAs: err is ErrTemporary, wraps cause, and is a *testError.
func errorsIsAs(err, cause error, as **testError) bool {
	return errors.Is(err, ErrTemporary) && errors.Is(err, cause) && errors.As(err, as)
}

// noWaits makes a retry immediate for one test.
func noWaits(t *testing.T) {
	t.Helper()
	old := RetryWaits
	RetryWaits = []time.Duration{0, 0, 0}
	t.Cleanup(func() { RetryWaits = old })
}

// reply is one answer of a flow: a turn, or text streamed and then an error.
type reply struct {
	turn   Turn
	stream string
	err    error
}

// flow is a Conversation that answers from a list and writes every
// request to a log shared with the other flows of a test.
type flow struct {
	name    string
	replies []reply
	log     *[]string
	results [][]ToolResult
}

func (f *flow) next(what string, onText func(string)) (*Turn, error) {
	*f.log = append(*f.log, f.name+":"+what)
	if len(f.replies) == 0 {
		return nil, fmt.Errorf("%s: script exhausted", f.name)
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	if r.err != nil {
		if r.stream != "" && onText != nil {
			onText(r.stream)
		}
		return nil, r.err
	}
	if r.turn.Text != "" && onText != nil {
		onText(r.turn.Text)
	}
	turn := r.turn
	return &turn, nil
}

func (f *flow) SendUser(_ context.Context, text string, onText func(string)) (*Turn, error) {
	return f.next("user "+text, onText)
}

func (f *flow) SendUserImages(_ context.Context, text string, images [][]byte, onText func(string)) (*Turn, error) {
	return f.next(fmt.Sprintf("user %s +%d", text, len(images)), onText)
}

func (f *flow) SendToolResults(_ context.Context, calls []ToolCall, results []ToolResult, onText func(string)) (*Turn, error) {
	f.results = append(f.results, results)
	ids := make([]string, len(calls))
	for i, c := range calls {
		ids[i] = c.ID
	}
	return f.next("results "+strings.Join(ids, ","), onText)
}

func (f *flow) Continue(_ context.Context, onText func(string)) (*Turn, error) {
	return f.next("continue", onText)
}

func asks(ids ...string) reply {
	t := Turn{Stop: StopToolUse, Usage: Usage{InputTokens: 10}}
	for _, id := range ids {
		t.ToolCalls = append(t.ToolCalls, call(id, "tool_"+id))
	}
	return reply{turn: t}
}

func says(text string) reply {
	return reply{turn: Turn{Text: text, Stop: StopEnd, Usage: Usage{InputTokens: 7}}}
}

// stepLog is a Steps that writes what it is told to a log and can
// refuse one step.
type stepLog struct {
	log       *[]string
	failStart string
	failEnd   string
	failReply bool
}

func (s *stepLog) Replied(_ context.Context, turn *Turn, final bool) error {
	*s.log = append(*s.log, fmt.Sprintf("replied calls=%d final=%v", len(turn.ToolCalls), final))
	if s.failReply {
		return errors.New("the reply could not be written down")
	}
	return nil
}

func (s *stepLog) ToolStarted(_ context.Context, c ToolCall) error {
	*s.log = append(*s.log, "started "+c.ID)
	if c.ID == s.failStart {
		return errors.New("the journal is full")
	}
	return nil
}

func (s *stepLog) ToolFinished(_ context.Context, c ToolCall, res *ToolResult, ran bool) error {
	*s.log = append(*s.log, fmt.Sprintf("finished %s ran=%v %s", c.ID, ran, res.Text))
	if c.ID == s.failEnd {
		return errors.New("the result could not be written down")
	}
	return nil
}

func logged(log []string) string { return strings.Join(log, " | ") }

// Every step is reported once it has happened and before the next.
func TestRunReportsEveryStepInOrder(t *testing.T) {
	var log []string
	conv := &flow{name: "c", log: &log, replies: []reply{asks("a", "b"), says("Done.")}}
	tools := toolFunc(func(c ToolCall) ToolResult {
		log = append(log, "ran "+c.ID)
		return ToolResult{Text: "r" + c.ID}
	})
	res, err := Run(context.Background(), conv, tools, "q", RunConfig{
		Steps: &stepLog{log: &log},
		OnEvent: func(e Event) {
			if e.Kind != EventText {
				log = append(log, "event "+string(e.Kind)+" "+e.Call.ID)
			}
		},
	})
	if err != nil || res.Ended != EndedAnswered || res.ToolCalls != 2 {
		t.Fatalf("res %+v err %v", res, err)
	}
	want := "c:user q | replied calls=2 final=false" +
		" | started a | event tool_started a | ran a | finished a ran=true ra | event tool_finished a" +
		" | started b | event tool_started b | ran b | finished b ran=true rb | event tool_finished b" +
		" | c:results a,b | replied calls=0 final=true"
	if got := logged(log); got != want {
		t.Fatalf("steps\n got %s\nwant %s", got, want)
	}
	if res.LastUsage.InputTokens != 7 || res.Usage.InputTokens != 17 {
		t.Fatalf("usage %+v last %+v", res.Usage, res.LastUsage)
	}
}

// Nothing is done that could not be written down first.
func TestRunStopsWhenAStepCannotBeWritten(t *testing.T) {
	var log []string
	ran := 0
	tools := toolFunc(func(ToolCall) ToolResult { ran++; return ToolResult{Text: "ok"} })

	conv := &flow{name: "c", log: &log, replies: []reply{asks("a", "b"), says("Done.")}}
	_, err := Run(context.Background(), conv, tools, "q", RunConfig{Steps: &stepLog{log: &log, failStart: "b"}})
	if err == nil || err.Error() != "the journal is full" || ran != 1 {
		t.Fatalf("a start that failed: err %v, %d tools ran", err, ran)
	}
	if got := logged(log); strings.Contains(got, "finished b") || strings.Contains(got, "c:results") {
		t.Fatalf("the run went on: %s", got)
	}

	log, ran = nil, 0
	conv = &flow{name: "c", log: &log, replies: []reply{asks("a", "b"), says("Done.")}}
	_, err = Run(context.Background(), conv, tools, "q", RunConfig{Steps: &stepLog{log: &log, failEnd: "a"}})
	if err == nil || err.Error() != "the result could not be written down" || ran != 1 {
		t.Fatalf("a result that failed: err %v, %d tools ran", err, ran)
	}

	log, ran = nil, 0
	conv = &flow{name: "c", log: &log, replies: []reply{asks("a"), says("Done.")}}
	_, err = Run(context.Background(), conv, tools, "q", RunConfig{Steps: &stepLog{log: &log, failReply: true}})
	if err == nil || ran != 0 || strings.Contains(logged(log), "started") {
		t.Fatalf("a reply that failed: err %v, %d tools ran, %s", err, ran, logged(log))
	}
}

// After the allowed rounds a call is answered without running, and a
// model that asks again is stopped with none of its calls started.
func TestRunMaxRoundsAndTheNotice(t *testing.T) {
	var log []string
	ran := 0
	tools := toolFunc(func(ToolCall) ToolResult { ran++; return ToolResult{Text: "ok"} })
	conv := &flow{name: "c", log: &log, replies: []reply{asks("a"), asks("b"), asks("c"), says("Best I can say.")}}
	res, err := Run(context.Background(), conv, tools, "q", RunConfig{MaxRounds: 2, Steps: &stepLog{log: &log}})
	if err != nil || res.Ended != EndedAnswered || !res.ToolLimit || ran != 2 || res.ToolCalls != 2 {
		t.Fatalf("res %+v err %v ran %d", res, err, ran)
	}
	got := logged(log)
	if !strings.Contains(got, "finished c ran=false "+ToolLimitNotice) || strings.Contains(got, "started c") {
		t.Fatalf("the call over the limit: %s", got)
	}
	if r := conv.results[2][0]; !r.IsError || r.Text != ToolLimitNotice {
		t.Fatalf("result over the limit: %+v", r)
	}

	log, ran = nil, 0
	conv = &flow{name: "c", log: &log, replies: []reply{asks("a"), asks("b"), asks("c")}}
	res, err = Run(context.Background(), conv, tools, "q", RunConfig{MaxRounds: 1, Steps: &stepLog{log: &log}})
	if err != nil || res.Ended != EndedSteps || ran != 1 {
		t.Fatalf("stuck: res %+v err %v ran %d", res, err, ran)
	}
	got = logged(log)
	if !strings.HasSuffix(got, "c:results b | replied calls=1 final=false") || strings.Contains(got, "started c") || strings.Contains(got, "finished c") {
		t.Fatalf("the last reply of a stuck run: %s", got)
	}
}

// Calls in a reply that was cut off or declined are dropped.
func TestRunDropsCallsOfAReplyThatDidNotAskForTools(t *testing.T) {
	for stop, ended := range map[StopReason]Ended{StopMaxTokens: EndedTruncated, StopRefusal: EndedRefused, StopEnd: EndedAnswered} {
		var log []string
		ran := 0
		conv := &flow{name: "c", log: &log, replies: []reply{{turn: Turn{Text: "Let me", Stop: stop, ToolCalls: []ToolCall{call("a", "x")}}}}}
		res, err := Run(context.Background(), conv, toolFunc(func(ToolCall) ToolResult { ran++; return ToolResult{} }), "q",
			RunConfig{Steps: &stepLog{log: &log}})
		if err != nil || res.Ended != ended || ran != 0 || res.ToolCalls != 0 {
			t.Fatalf("%s: res %+v err %v ran %d", stop, res, err, ran)
		}
		if got := logged(log); got != "c:user q | replied calls=0 final=true" {
			t.Fatalf("%s: %s", stop, got)
		}
	}
}

func TestRunRetriesATemporaryFailure(t *testing.T) {
	noWaits(t)
	busy := Temporary(errors.New("the server is busy"))
	tools := toolFunc(func(ToolCall) ToolResult { return ToolResult{Text: "ok"} })

	// Before any text: tried again with Continue, since the failed
	// send left its message in the history.
	var log []string
	conv := &flow{name: "c", log: &log, replies: []reply{{err: busy}, {err: busy}, asks("a"), {err: busy}, says("Done.")}}
	res, err := Run(context.Background(), conv, tools, "q", RunConfig{})
	if err != nil || res.Text != "Done." {
		t.Fatalf("res %+v err %v", res, err)
	}
	if got := logged(log); got != "c:user q | c:continue | c:continue | c:results a | c:continue" {
		t.Fatalf("requests: %s", got)
	}

	// Three tries more, then the run fails.
	log = nil
	conv = &flow{name: "c", log: &log, replies: []reply{{err: busy}, {err: busy}, {err: busy}, {err: busy}, says("never")}}
	_, err = Run(context.Background(), conv, tools, "q", RunConfig{})
	if !errors.Is(err, ErrTemporary) || len(log) != 4 {
		t.Fatalf("err %v after %d requests", err, len(log))
	}

	// After text was streamed it is not: the person has seen half an answer.
	log = nil
	var shown strings.Builder
	conv = &flow{name: "c", log: &log, replies: []reply{{stream: "A van", err: busy}, says("never")}}
	_, err = Run(context.Background(), conv, tools, "q", RunConfig{OnEvent: func(e Event) { shown.WriteString(e.Text) }})
	if !errors.Is(err, ErrTemporary) || len(log) != 1 || shown.String() != "A van" {
		t.Fatalf("after text: err %v, %d requests, shown %q", err, len(log), shown.String())
	}

	// With an ended context it is not.
	log = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conv = &flow{name: "c", log: &log, replies: []reply{{err: busy}, says("never")}}
	_, err = Run(ctx, conv, tools, "q", RunConfig{})
	if err == nil || len(log) != 1 {
		t.Fatalf("ended context: err %v, %d requests", err, len(log))
	}

	// A request that fails after a tool round ends the run with its
	// error and with what the part that ran used.
	log = nil
	conv = &flow{name: "c", log: &log, replies: []reply{asks("a"), {err: errors.New("the provider could not be reached")}}}
	res, err = Run(context.Background(), conv, tools, "q", RunConfig{})
	if err == nil || err.Error() != "the provider could not be reached" || res == nil || res.ToolCalls != 1 || res.Usage.InputTokens != 10 {
		t.Fatalf("failure after a round: res %+v err %v", res, err)
	}

	// An error that is not temporary is not.
	log = nil
	conv = &flow{name: "c", log: &log, replies: []reply{{err: errors.New("the key is wrong")}, says("never")}}
	if _, err = Run(context.Background(), conv, tools, "q", RunConfig{}); err == nil || len(log) != 1 {
		t.Fatalf("plain error: err %v, %d requests", err, len(log))
	}
}

// A context that ends during the wait ends the run with its error.
func TestRunRetryWaitEndsWithTheContext(t *testing.T) {
	old := RetryWaits
	RetryWaits = []time.Duration{time.Hour}
	defer func() { RetryWaits = old }()
	var log []string
	conv := &flow{name: "c", log: &log, replies: []reply{{err: Temporary(errors.New("busy"))}, says("never")}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := Run(ctx, conv, toolFunc(func(ToolCall) ToolResult { return ToolResult{} }), "q", RunConfig{})
	if !errors.Is(err, context.DeadlineExceeded) || len(log) != 1 {
		t.Fatalf("err %v, %d requests", err, len(log))
	}
}

func TestRunAsksRefitBeforeEveryToolRound(t *testing.T) {
	var log []string
	var asked []Pending
	first := &flow{name: "first", log: &log, replies: []reply{asks("a"), asks("b", "c")}}
	second := &flow{name: "second", log: &log, replies: []reply{says("Done.")}}
	tools := toolFunc(func(c ToolCall) ToolResult { return ToolResult{Text: "r" + c.ID, Images: [][]byte{{1}}} })
	res, err := Run(context.Background(), first, tools, "q", RunConfig{
		Refit: func(_ context.Context, p *Pending) (Conversation, error) {
			asked = append(asked, *p)
			if len(asked) == 1 {
				return nil, nil
			}
			// The second round is refitted, and loses its pictures.
			for i := range p.Results {
				p.Results[i].Images = nil
				p.Results[i].Text += " (pictures left out)"
			}
			return second, nil
		},
	})
	if err != nil || res.Text != "Done." {
		t.Fatalf("res %+v err %v", res, err)
	}
	if got := logged(log); got != "first:user q | first:results a | second:results b,c" {
		t.Fatalf("requests: %s", got)
	}
	if len(asked) != 2 || asked[0].Refused != nil || asked[1].Refused != nil ||
		len(asked[0].Calls) != 1 || len(asked[1].Calls) != 2 || asked[0].Results[0].Text != "ra" ||
		asked[1].LastUsage.InputTokens != 10 {
		t.Fatalf("what Refit was asked: %+v", asked)
	}
	if got := second.results[0]; len(got) != 2 || got[0].Text != "rb (pictures left out)" || got[0].Images != nil || got[1].Text != "rc (pictures left out)" {
		t.Fatalf("results the new conversation got: %+v", got)
	}
}

func TestRunRefitsAfterARefusal(t *testing.T) {
	tools := toolFunc(func(c ToolCall) ToolResult { return ToolResult{Text: "r" + c.ID} })
	for _, refusal := range []error{ErrContextTooLong, marked(errors.New("413"), ErrRequestTooLarge)} {
		// With a tool round pending the new conversation gets the results.
		var log []string
		var asked []error
		first := &flow{name: "first", log: &log, replies: []reply{asks("a"), {err: refusal}}}
		second := &flow{name: "second", log: &log, replies: []reply{says("Done.")}}
		res, err := Run(context.Background(), first, tools, "q", RunConfig{
			Refit: func(_ context.Context, p *Pending) (Conversation, error) {
				asked = append(asked, p.Refused)
				if p.Refused == nil {
					return nil, nil
				}
				if len(p.Calls) != 1 || len(p.Results) != 1 {
					t.Errorf("pending round: %+v", p)
				}
				return second, nil
			},
		})
		if err != nil || res.Text != "Done." {
			t.Fatalf("res %+v err %v", res, err)
		}
		if got := logged(log); got != "first:user q | first:results a | second:results a" {
			t.Fatalf("requests: %s", got)
		}
		if len(asked) != 2 || asked[0] != nil || !errors.Is(asked[1], refusal) {
			t.Fatalf("refusals Refit saw: %v", asked)
		}

		// With the user message pending it gets Continue: it holds the message already.
		log = nil
		first = &flow{name: "first", log: &log, replies: []reply{{err: refusal}}}
		second = &flow{name: "second", log: &log, replies: []reply{says("Done.")}}
		res, err = Run(context.Background(), first, tools, "q", RunConfig{
			Images: [][]byte{{1}},
			Refit: func(_ context.Context, p *Pending) (Conversation, error) {
				if len(p.Calls) != 0 || !errors.Is(p.Refused, refusal) {
					t.Errorf("pending: %+v", p)
				}
				return second, nil
			},
		})
		if err != nil || res.Text != "Done." {
			t.Fatalf("res %+v err %v", res, err)
		}
		if got := logged(log); got != "first:user q +1 | second:continue" {
			t.Fatalf("requests: %s", got)
		}

		// nil ends the run with the refusal.
		log = nil
		first = &flow{name: "first", log: &log, replies: []reply{{err: refusal}}}
		_, err = Run(context.Background(), first, tools, "q", RunConfig{
			Refit: func(context.Context, *Pending) (Conversation, error) { return nil, nil },
		})
		if !errors.Is(err, refusal) || len(log) != 1 {
			t.Fatalf("nil from Refit: err %v, %d requests", err, len(log))
		}

		// Without Refit the refusal is the end.
		log = nil
		first = &flow{name: "first", log: &log, replies: []reply{{err: refusal}}}
		if _, err = Run(context.Background(), first, tools, "q", RunConfig{}); !errors.Is(err, refusal) || len(log) != 1 {
			t.Fatalf("no Refit: err %v, %d requests", err, len(log))
		}
	}

	// An error from Refit ends the run with that error.
	var log []string
	first := &flow{name: "first", log: &log, replies: []reply{{err: ErrContextTooLong}}}
	broken := errors.New("the notes could not be stored")
	_, err := Run(context.Background(), first, tools, "q", RunConfig{
		Refit: func(context.Context, *Pending) (Conversation, error) { return nil, broken },
	})
	if !errors.Is(err, broken) || errors.Is(err, ErrContextTooLong) {
		t.Fatalf("error from Refit: %v", err)
	}
}

// A conversation that is refused however short it is made does not
// keep the run going for ever.
func TestRunRefitsAtMostMaxRefits(t *testing.T) {
	var log []string
	refits := 0
	var refit func(context.Context, *Pending) (Conversation, error)
	refit = func(context.Context, *Pending) (Conversation, error) {
		refits++
		return &flow{name: fmt.Sprint("c", refits), log: &log, replies: []reply{{err: ErrContextTooLong}}}, nil
	}
	first := &flow{name: "c0", log: &log, replies: []reply{{err: ErrContextTooLong}}}
	_, err := Run(context.Background(), first, toolFunc(func(ToolCall) ToolResult { return ToolResult{} }), "q", RunConfig{Refit: refit})
	if !errors.Is(err, ErrContextTooLong) || refits != MaxRefits || len(log) != MaxRefits+1 {
		t.Fatalf("err %v after %d refits and %d requests", err, refits, len(log))
	}
}

func TestRunResumeStartsWithContinue(t *testing.T) {
	var log []string
	conv := &flow{name: "c", log: &log, replies: []reply{asks("a"), says("Done.")}}
	res, err := Run(context.Background(), conv, toolFunc(func(ToolCall) ToolResult { return ToolResult{Text: "ok"} }),
		"not sent", RunConfig{Resume: true, Images: [][]byte{{1}}})
	if err != nil || res.Text != "Done." {
		t.Fatalf("res %+v err %v", res, err)
	}
	if got := logged(log); got != "c:continue | c:results a" {
		t.Fatalf("requests: %s", got)
	}
}

// pairTools is a toolbox whose "look" calls may run together. Each
// look waits until its sibling is running too; an "act" must never
// see another call running.
type pairTools struct {
	t       *testing.T
	running atomic.Int32
	both    chan struct{}
	once    sync.Once
	overlap atomic.Bool
}

func (p *pairTools) Together(c ToolCall) bool { return c.Name == "look" }

func (p *pairTools) Call(_ context.Context, c ToolCall) ToolResult {
	n := p.running.Add(1)
	defer p.running.Add(-1)
	if c.Name == "look" {
		if n == 2 {
			p.once.Do(func() { close(p.both) })
		}
		select {
		case <-p.both:
		case <-time.After(10 * time.Second):
			p.t.Errorf("call %s never saw its sibling running", c.ID)
		}
		return ToolResult{Text: "saw " + c.ID}
	}
	if n != 1 {
		p.overlap.Store(true)
	}
	time.Sleep(5 * time.Millisecond)
	return ToolResult{Text: "did " + c.ID}
}

// guardSteps fails the test when two goroutines are inside a step or
// an event at once.
type guardSteps struct {
	t      *testing.T
	inside atomic.Int32
	mu     sync.Mutex
	log    []string
}

func (g *guardSteps) enter(what string) {
	if g.inside.Add(1) != 1 {
		g.t.Errorf("two goroutines were told of a step at once (%s)", what)
	}
	time.Sleep(time.Millisecond)
	g.mu.Lock()
	g.log = append(g.log, what)
	g.mu.Unlock()
	g.inside.Add(-1)
}

func (g *guardSteps) Replied(context.Context, *Turn, bool) error { g.enter("replied"); return nil }
func (g *guardSteps) ToolStarted(_ context.Context, c ToolCall) error {
	g.enter("started " + c.ID)
	return nil
}
func (g *guardSteps) ToolFinished(_ context.Context, c ToolCall, _ *ToolResult, _ bool) error {
	g.enter("finished " + c.ID)
	return nil
}

func TestRunRunsNeighboursTogetherWhenTheToolboxAllows(t *testing.T) {
	var log []string
	round := Turn{Stop: StopToolUse, ToolCalls: []ToolCall{
		{ID: "act1", Name: "act"}, {ID: "l1", Name: "look"}, {ID: "l2", Name: "look"}, {ID: "act2", Name: "act"}, {ID: "act3", Name: "act"},
	}}
	conv := &flow{name: "c", log: &log, replies: []reply{{turn: round}, says("Done.")}}
	tools := &pairTools{t: t, both: make(chan struct{})}
	steps := &guardSteps{t: t}
	res, err := Run(context.Background(), conv, tools, "q", RunConfig{
		Steps:   steps,
		OnEvent: func(e Event) { steps.enter("event " + string(e.Kind)) },
	})
	if err != nil || res.ToolCalls != 5 {
		t.Fatalf("res %+v err %v", res, err)
	}
	if tools.overlap.Load() {
		t.Fatal("a call that must run alone ran next to another")
	}
	// Results are in the order of the calls whatever finished first.
	var texts []string
	for _, r := range conv.results[0] {
		texts = append(texts, r.Text)
	}
	if got := strings.Join(texts, ","); got != "did act1,saw l1,saw l2,did act2,did act3" {
		t.Fatalf("results: %s", got)
	}
	// Both calls of the group were written down as started before either finished.
	at := map[string]int{}
	for i, line := range steps.log {
		if _, seen := at[line]; !seen {
			at[line] = i
		}
	}
	for _, id := range []string{"l1", "l2"} {
		for _, other := range []string{"l1", "l2"} {
			if at["started "+id] > at["finished "+other] {
				t.Fatalf("%s started after %s finished: %v", id, other, steps.log)
			}
		}
	}
	if at["finished act1"] > at["started l1"] || at["finished l1"] > at["started act2"] || at["finished l2"] > at["started act2"] ||
		at["finished act2"] > at["started act3"] {
		t.Fatalf("order: %v", steps.log)
	}
}

// A toolbox that does not say so never has two calls running at once.
func TestRunRunsCallsOneAtATimeByDefault(t *testing.T) {
	var log []string
	var running, most atomic.Int32
	tools := toolFunc(func(ToolCall) ToolResult {
		n := running.Add(1)
		defer running.Add(-1)
		if n > most.Load() {
			most.Store(n)
		}
		time.Sleep(2 * time.Millisecond)
		return ToolResult{}
	})
	conv := &flow{name: "c", log: &log, replies: []reply{asks("a", "b", "c"), says("Done.")}}
	if _, err := Run(context.Background(), conv, tools, "q", RunConfig{}); err != nil {
		t.Fatal(err)
	}
	if most.Load() != 1 {
		t.Fatalf("%d calls ran at once", most.Load())
	}
}
