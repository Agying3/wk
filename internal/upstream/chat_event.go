package upstream

// ChatEvent is delivered synchronously. Frame is borrowed, read-only and
// retains choice/tool indexes, usage, refusal, reasoning and field presence.
// A terminal marker closes the transport even after an error event.
type ChatEvent struct {
	Kind  ChatEventKind
	Frame map[string]any
	// Synthesized distinguishes a locally generated end marker from [DONE].
	Synthesized bool
}

type ChatEventKind uint8

const (
	ChatFrame ChatEventKind = iota
	ChatFailure
	ChatEnd
)

// ChatEventSink consumes normalized events in order. An error stops reads.
// Raw passthrough never enters this interface.
type ChatEventSink interface {
	WriteChatEvent(ChatEvent) error
}
