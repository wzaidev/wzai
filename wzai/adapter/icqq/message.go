//go:build icqq

package adaptericqq

import (
	"strconv"

	"github.com/wzai/wzai/core"
	lcgqmsg "lcgq/message"
)

// fromChain converts a lcgq MessageChain to the wzai Message model.
func fromChain(chain *lcgqmsg.MessageChain) *core.Message {
	out := &core.Message{}
	if chain == nil {
		return out
	}
	out.Raw = chain.ToPreviewString()
	for _, e := range chain.Entities {
		seg := fromEntity(e)
		if seg.Type == "" {
			continue
		}
		out.Segments = append(out.Segments, seg)
	}
	return out
}

// fromTextMessage converts a plain-text message (lcgq events carry raw text)
// to the wzai Message model.
func fromTextMessage(text string) *core.Message {
	out := &core.Message{Raw: text}
	if text != "" {
		out.Segments = append(out.Segments, core.S.Text(text))
	}
	return out
}

func fromEntity(e lcgqmsg.IMessageEntity) core.Segment {
	switch x := e.(type) {
	case *lcgqmsg.TextEntity:
		return core.S.Text(x.Text)
	case *lcgqmsg.FaceEntity:
		return core.S.Face(strconv.FormatInt(int64(x.Id), 10))
	case *lcgqmsg.AtEntity:
		qq := strconv.FormatInt(x.Uin, 10)
		if x.Uin == 0 {
			qq = "all"
		}
		return core.Segment{Type: "at", Data: map[string]string{
			"qq":      qq,
			"display": x.Name,
		}}
	case *lcgqmsg.ImageEntity:
		return core.Segment{
			Type: "image",
			Data: map[string]string{
				"url":     x.Url,
				"width":   strconv.Itoa(int(x.Width)),
				"height":  strconv.Itoa(int(x.Height)),
				"summary": x.Summary,
			},
			Attach: &core.Attachment{URL: x.Url},
		}
	case *lcgqmsg.ReplyEntity:
		return core.Segment{Type: "reply", Data: map[string]string{
			"id":      replyMsgID(x.Seq, x.Rand),
			"seq":     strconv.FormatInt(int64(x.Seq), 10),
			"rand":    strconv.FormatInt(int64(x.Rand), 10),
			"user_id": strconv.FormatInt(x.Uin, 10),
		}}
	case *lcgqmsg.AudioEntity:
		return core.Segment{Type: "record", Data: map[string]string{
			"url":      x.Url,
			"duration": strconv.Itoa(int(x.Duration)),
		}}
	case *lcgqmsg.VideoEntity:
		return core.Segment{Type: "video", Data: map[string]string{
			"url":      x.Url,
			"duration": strconv.Itoa(int(x.Duration)),
		}}
	case *lcgqmsg.FileEntity:
		return core.Segment{Type: "file", Data: map[string]string{
			"name": x.Name,
			"size": strconv.FormatInt(x.Size, 10),
			"url":  x.Url,
		}}
	}
	return core.Segment{}
}

// toChain converts a wzai message to a lcgq MessageChain.
func toChain(m *core.Message) *lcgqmsg.MessageChain {
	out := lcgqmsg.NewMessageChain()
	if m == nil {
		return out
	}
	for _, seg := range m.Segments {
		switch seg.Type {
		case "text":
			out.Text(seg.Data["text"])
		case "at":
			if seg.Data["qq"] == "all" {
				out.At(0, "全体成员")
			} else {
				out.At(atoi64Str(seg.Data["qq"]), seg.Data["display"])
			}
		case "face":
			out.Face(int32(atoi64Str(seg.Data["id"])))
		case "image":
			url := firstNonEmpty(seg.Data["url"], seg.Data["file"])
			if url != "" {
				out.Image(url)
			}
		case "record":
			url := firstNonEmpty(seg.Data["url"], seg.Data["file"])
			if url != "" {
				out.Add(lcgqmsg.NewAudioEntity(url, int32(atoi64Str(seg.Data["duration"]))))
			}
		case "video":
			url := firstNonEmpty(seg.Data["url"], seg.Data["file"])
			if url != "" {
				out.Add(lcgqmsg.NewVideoEntity(url, int32(atoi64Str(seg.Data["duration"]))))
			}
		case "reply":
			seq, rand, ok := parseMsgID(seg.Data["id"])
			if !ok {
				seq = int32(atoi64Str(seg.Data["seq"]))
				rand = int32(atoi64Str(seg.Data["rand"]))
			}
			out.Reply(seq, rand, atoi64Str(seg.Data["user_id"]))
		default:
			// Unknown segment: ignore (matches mioku's fallback for unknown types).
		}
	}
	return out
}

// replyMsgID builds a message id from a seq/rand pair.
func replyMsgID(seq, rand int32) string {
	return strconv.FormatInt(int64(seq), 10) + ":" + strconv.FormatInt(int64(rand), 10)
}

func atoi64Str(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
