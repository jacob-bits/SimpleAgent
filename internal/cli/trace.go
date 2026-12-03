package cli

import (
	"fmt"
	"io"

	"simpleagent/internal/agent"
)

func newEventSink(w io.Writer) agent.EventSink {
	return func(event agent.Event) {
		writeTrace(w, event)
	}
}

func writeTrace(w io.Writer, event agent.Event) {
	prefix := "trace "
	if event.RunID != "" {
		prefix = "trace run=" + sanitizeError(event.RunID) + " "
	}
	switch event.Kind {
	case agent.EventStep:
		_, _ = fmt.Fprintf(w,
			"%sstep=%d thought=%q action=%q input=%q final=%t\n",
			prefix, event.Step, event.Thought, event.Action, event.ActionInput, event.Final,
		)
	case agent.EventTool:
		_, _ = fmt.Fprintf(w,
			"%stool step=%d action=%q status=%s observation=%q\n",
			prefix, event.Step, event.Action, event.Status, event.Observation,
		)
	case agent.EventControl:
		_, _ = fmt.Fprintf(w, "%scontrol step=%d text=%q\n", prefix, event.Step, event.Control)
	case agent.EventStop:
		if event.Err != nil {
			_, _ = fmt.Fprintf(w,
				"%sstop reason=%s steps=%d error=%q\n",
				prefix, event.StopReason, event.Step, sanitizeError(event.Err.Error()),
			)
			return
		}
		_, _ = fmt.Fprintf(w, "%sstop reason=%s steps=%d\n", prefix, event.StopReason, event.Step)
	}
}
