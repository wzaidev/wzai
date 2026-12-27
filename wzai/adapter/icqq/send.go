//go:build icqq

package adaptericqq

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/wzai/wzai/core"
	lcgq "lcgq"
)

// sendMessage builds a lcgq MessageChain and sends it via the client.
func (b *botConn) sendMessage(cli *lcgq.Client, target core.MessageTarget, m *core.Message) (*core.SentMessage, error) {
	if m == nil {
		return nil, errors.New("icqq: nil message")
	}
	chain := toChain(m)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	switch target.Type {
	case "group":
		gid, err := strconv.ParseInt(target.GroupID, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("icqq: bad group_id %q", target.GroupID)
		}
		seq, rand, err := cli.SendGroupMessage(ctx, gid, chain)
		if err != nil {
			return nil, fmt.Errorf("icqq: group send failed: %w", err)
		}
		return &core.SentMessage{MessageID: makeMsgID(seq, rand)}, nil
	case "private":
		uid, err := strconv.ParseInt(target.UserID, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("icqq: bad user_id %q", target.UserID)
		}
		seq, rand, err := cli.SendPrivateMessage(ctx, uid, chain)
		if err != nil {
			return nil, fmt.Errorf("icqq: private send failed: %w", err)
		}
		return &core.SentMessage{MessageID: makeMsgID(seq, rand)}, nil
	default:
		return nil, fmt.Errorf("icqq: unsupported target type %q", target.Type)
	}
}
