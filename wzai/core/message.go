package core

import (
	"strings"
)

// Attachment describes a media payload carried by a segment.
type Attachment struct {
	ID   string `json:"id,omitempty"`
	URL  string `json:"url,omitempty"`
	File string `json:"file,omitempty"`
	Data []byte `json:"data,omitempty"`
	Mime string `json:"mime,omitempty"`
	Size int64  `json:"size,omitempty"`
	Name string `json:"name,omitempty"`
}

// Segment is a typed content unit of a Message.
type Segment struct {
	Type   string            `json:"type"`
	Data   map[string]string `json:"data"`
	Attach *Attachment       `json:"attachment,omitempty"`
}

func (s Segment) IsText() bool { return s.Type == "text" }

func (s Segment) Text() string {
	if s.Type == "text" {
		return s.Data["text"]
	}
	return ""
}

// Message is an ordered list of segments.
type Message struct {
	Segments []Segment `json:"segments"`
	Raw      string    `json:"raw_message,omitempty"`
}

func (m *Message) String() string {
	if m == nil {
		return ""
	}
	var b strings.Builder
	for _, s := range m.Segments {
		switch s.Type {
		case "text":
			b.WriteString(s.Data["text"])
		case "at":
			b.WriteString("[@" + s.Data["qq"] + "]")
		case "image":
			b.WriteString("[图片]")
		case "face":
			b.WriteString("[表情]")
		case "reply":
			// skip
		default:
			b.WriteString("[" + s.Type + "]")
		}
	}
	return b.String()
}

func (m *Message) Text() string {
	if m == nil {
		return ""
	}
	var b strings.Builder
	for _, s := range m.Segments {
		if s.Type == "text" {
			b.WriteString(s.Data["text"])
		}
	}
	return b.String()
}

func (m *Message) FilterByType(t string) []Segment {
	if m == nil {
		return nil
	}
	var out []Segment
	for _, s := range m.Segments {
		if s.Type == t {
			out = append(out, s)
		}
	}
	return out
}

// AtOf returns the ids of everyone at-mentioned.
func (m *Message) AtOf() []string {
	if m == nil {
		return nil
	}
	var out []string
	for _, s := range m.Segments {
		if s.Type == "at" {
			if qq := s.Data["qq"]; qq != "" {
				out = append(out, qq)
			}
		}
	}
	return out
}

// QuoteID returns the replied-to message id, if any.
func (m *Message) QuoteID() string {
	if m == nil {
		return ""
	}
	for _, s := range m.Segments {
		if s.Type == "reply" {
			return s.Data["id"]
		}
	}
	return ""
}

// HasType reports whether the message contains a segment of the given type.
func (m *Message) HasType(t string) bool {
	if m == nil {
		return false
	}
	for _, s := range m.Segments {
		if s.Type == t {
			return true
		}
	}
	return false
}

// MessageTarget identifies where to send a message.
type MessageTarget struct {
	Type    string `json:"type"` // private | group
	UserID  string `json:"user_id,omitempty"`
	GroupID string `json:"group_id,omitempty"`
}

// SentMessage is returned after a successful send.
type SentMessage struct {
	MessageID string `json:"message_id,omitempty"`
}

// S is the segment builder namespace (mimics mioku's ctx.segment).
var S = SegmentBuilder{}

type SegmentBuilder struct{}

func (SegmentBuilder) Text(t string) Segment {
	return Segment{Type: "text", Data: map[string]string{"text": t}}
}
func (SegmentBuilder) At(target string) Segment {
	return Segment{Type: "at", Data: map[string]string{"qq": target}}
}
func (SegmentBuilder) Image(file string) Segment {
	return Segment{Type: "image", Data: map[string]string{"file": file}}
}
func (SegmentBuilder) ImageBytes(data []byte, mime string) Segment {
	return Segment{Type: "image", Data: map[string]string{}, Attach: &Attachment{Data: data, Mime: mime}}
}
func (SegmentBuilder) Record(file string) Segment {
	return Segment{Type: "record", Data: map[string]string{"file": file}}
}
func (SegmentBuilder) Video(file string) Segment {
	return Segment{Type: "video", Data: map[string]string{"file": file}}
}
func (SegmentBuilder) Face(id string) Segment {
	return Segment{Type: "face", Data: map[string]string{"id": id}}
}
func (SegmentBuilder) Reply(id string) Segment {
	return Segment{Type: "reply", Data: map[string]string{"id": id}}
}
func (SegmentBuilder) Raw(t string, data map[string]string) Segment {
	return Segment{Type: t, Data: data}
}

// File is a generic file attachment segment.
func (SegmentBuilder) File(name, file string) Segment {
	return Segment{Type: "file", Data: map[string]string{"name": name, "file": file}}
}

// Forward is a merged-forward message segment built from nodes.
func (SegmentBuilder) Forward(id string) Segment {
	return Segment{Type: "forward", Data: map[string]string{"id": id}}
}

// Node is one entry of a merged-forward message.
func (SegmentBuilder) Node(userID, nickname string, content any) Segment {
	m := AsMessage(content)
	return Segment{Type: "node", Data: map[string]string{
		"user_id":  userID,
		"nickname": nickname,
		"content":  m.String(),
	}}
}

// JSON is a rich JSON card segment (OneBot json).
func (SegmentBuilder) JSON(data string) Segment {
	return Segment{Type: "json", Data: map[string]string{"data": data}}
}

// Markdown is a markdown message segment (supported by some implementations).
func (SegmentBuilder) Markdown(content string) Segment {
	return Segment{Type: "markdown", Data: map[string]string{"content": content}}
}

// Poke is an inline poke segment.
func (SegmentBuilder) Poke(target string) Segment {
	return Segment{Type: "poke", Data: map[string]string{"qq": target}}
}

// AtAll mentions everyone in the group.
func (SegmentBuilder) AtAll() Segment {
	return Segment{Type: "at", Data: map[string]string{"qq": "all"}}
}

// AsMessage normalizes various inputs into *Message.
func AsMessage(v any) *Message {
	switch x := v.(type) {
	case nil:
		return &Message{}
	case *Message:
		if x == nil {
			// 避免把 typed-nil 传给下游导致空指针。
			return &Message{}
		}
		return x
	case Message:
		return &x
	case Segment:
		return &Message{Segments: []Segment{x}}
	case string:
		return &Message{Segments: []Segment{S.Text(x)}, Raw: x}
	case []Segment:
		return &Message{Segments: x}
	default:
		return &Message{Segments: []Segment{S.Text(toString(v))}}
	}
}
