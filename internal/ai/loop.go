package ai

import "context"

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
// tools. After that it is told to answer with what it has, and if it
// asks again the run stops. It stops a loop that never finishes.
const MaxToolRounds = 24

// RunConfig sets up one run.
type RunConfig struct {
	OnEvent func(Event)
	// Images are JPEG pictures sent with the user message.
	Images [][]byte
}

// RunResult is the outcome of one run.
type RunResult struct {
	Text  string
	Usage Usage
	// Model is the model that gave the last reply.
	Model     string
	ToolCalls int
	Ended     Ended
	// ToolLimit is true when the model reached MaxToolRounds.
	ToolLimit bool
}

const toolLimitNotice = "Tool limit for this question reached. Do not call more tools; answer now with what you have, and say what you could not check."

// Run sends one user message and works the conversation until the
// model answers: it runs the tools the model asks for and feeds the
// results back.
func Run(ctx context.Context, conv Conversation, tools Toolbox, userText string, cfg RunConfig) (*RunResult, error) {
	emit := func(e Event) {
		if cfg.OnEvent != nil {
			cfg.OnEvent(e)
		}
	}
	onText := func(delta string) { emit(Event{Kind: EventText, Text: delta}) }

	res := &RunResult{}
	var turn *Turn
	var err error
	if len(cfg.Images) > 0 {
		turn, err = conv.SendUserImages(ctx, userText, cfg.Images, onText)
	} else {
		turn, err = conv.SendUser(ctx, userText, onText)
	}
	rounds := 0
	for {
		if err != nil {
			return res, err
		}
		res.Usage.Add(turn.Usage)
		res.Model = turn.Model
		res.Text += turn.Text

		switch turn.Stop {
		case StopRefusal:
			res.Ended = EndedRefused
			return res, nil
		case StopMaxTokens:
			res.Ended = EndedTruncated
			return res, nil
		case StopEnd:
			res.Ended = EndedAnswered
			return res, nil
		}
		if turn.Stop == StopPause {
			turn, err = conv.Continue(ctx, onText)
			continue
		}

		// StopToolUse.
		rounds++
		if rounds > MaxToolRounds+1 {
			// It was told to answer and asked for tools again.
			res.Ended = EndedSteps
			return res, nil
		}
		res.ToolLimit = rounds > MaxToolRounds
		calls := turn.ToolCalls
		results := make([]ToolResult, len(calls))
		for i := range calls {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if res.ToolLimit {
				results[i] = ToolResult{IsError: true, Text: toolLimitNotice}
				continue
			}
			call := calls[i]
			emit(Event{Kind: EventToolStarted, Call: &call})
			results[i] = tools.Call(ctx, call)
			res.ToolCalls++
			emit(Event{Kind: EventToolFinished, Call: &call, Result: &results[i]})
		}
		if res.Text != "" {
			res.Text += "\n\n"
			emit(Event{Kind: EventText, Text: "\n\n"})
		}
		turn, err = conv.SendToolResults(ctx, calls, results, onText)
	}
}
