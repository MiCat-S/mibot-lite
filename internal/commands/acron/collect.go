package acron

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
)

const collectLimit = 100

func collectCount(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 || n > collectLimit {
		return 0, kit.Failf("每次收集的条数请写 0–%d，0 不限", collectLimit)
	}
	return n, nil
}

// 用户名可能转给别人，创建和修改时就换成固定的 ID。
func collectSenders(ctx context.Context, client *bot.Client, value string) (string, error) {
	if value == "*" {
		return value, nil
	}
	parts := strings.Split(strings.ReplaceAll(value, "，", ","), ",")
	if len(parts) > 5 {
		return "", kit.Fail("最多指定 5 个发送者，用逗号分隔")
	}
	for i, part := range parts {
		id := strings.TrimSpace(part)
		if strings.HasPrefix(id, "@") {
			peer, err := client.ResolveTarget(ctx, id)
			if err != nil {
				return "", kit.FailWith("找不到发送者 "+id, err)
			}
			id = bot.PeerID(peerOf(peer, client.SelfID()))
		}
		sender, ok := bot.PeerFromID(id)
		if !ok {
			return "", kit.Fail("发送者请写 * 或用逗号分隔的 ID、@用户名")
		}
		parts[i] = bot.PeerID(sender)
	}
	return strings.Join(parts, ","), nil
}

func collectHistory(ctx context.Context, client *bot.Client, peer tg.InputPeerClass, last, offset, limit int) ([]tg.MessageClass, error) {
	resp, err := client.API().MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peer, MinID: last, OffsetID: offset, Limit: limit})
	if err != nil {
		return nil, kit.FailWith("读取来源对话失败", err)
	}
	items, _ := client.Unpack(resp)
	return items, nil
}

// 初次收集从当前最后一条之后开始，不把创建任务之前的历史消息发出去。
func collectSource(ctx context.Context, client *bot.Client, chat string) (string, string, error) {
	if len(strings.Fields(chat)) != 1 {
		return "", "", kit.Fail("请写一个来源对话")
	}
	peer, id, err := resolveChat(ctx, client, chat, "")
	if err != nil {
		return "", "", err
	}
	items, err := collectHistory(ctx, client, peer, 0, 0, 1)
	if err != nil {
		return "", "", err
	}
	last := 0
	if len(items) > 0 {
		last = kit.MessageID(items[0])
	}
	return id, strconv.Itoa(last), nil
}

func editCollect(ctx context.Context, client *bot.Client, field, value string) (taskEdit, error) {
	var id, last, sender string
	var count int
	var err error
	switch field {
	case "source":
		id, last, err = collectSource(ctx, client, value)
	case "sender":
		sender, err = collectSenders(ctx, client, value)
	case "count":
		count, err = collectCount(value)
	}
	if err != nil {
		return nil, err
	}
	return func(t *task, _ int) error {
		if t.Type != "collect" {
			return kit.Fail("只有 collect 能改来源、发送者或条数")
		}
		switch field {
		case "source":
			if t.SourceChatID != id {
				t.SourceChatID, t.LastSeenID = id, last
			}
			t.SourceChat = value
		case "sender":
			t.Sender = sender
		case "count":
			t.MaxCount = count
		}
		return nil
	}, nil
}

func matchesSender(client *bot.Client, raw *tg.Message, senders []string, since int) bool {
	msg, ok := bot.Envelope(raw, client.SelfID(), false, client.Peers())
	if !ok {
		return false
	}
	if senders[0] != "*" {
		return raw.Date >= since && slices.Contains(senders, bot.PeerID(msg.Sender))
	}
	user, ok := msg.Sender.(*tg.PeerUser)
	if !ok {
		return false
	}
	info, _ := client.Peers().User(user.UserID)
	return !info.Bot
}

func (s *service) collect(ctx context.Context, client *bot.Client, t *task, to tg.InputPeerClass) (string, []int, error) {
	from, sourceID, err := resolveChat(ctx, client, t.SourceChat, t.SourceChatID)
	if err != nil {
		return "", nil, err
	}
	if sourceID != t.SourceChatID {
		return "", nil, kit.Failf("来源已指向另一个对话，请用 edit %s source 修改来源", t.ID)
	}
	last := messageID(t.LastSeenID)
	items, err := collectHistory(ctx, client, from, last, 0, collectLimit)
	if err != nil {
		return "", nil, err
	}
	note := ""
	// 私聊共用消息编号，删除消息也会留下空号。满一页时再查一条确认是否真的漏了。
	if len(items) == collectLimit && kit.MessageID(items[len(items)-1]) > last+1 {
		older, err := collectHistory(ctx, client, from, last, kit.MessageID(items[len(items)-1]), 1)
		if err != nil {
			return "", nil, err
		}
		if len(older) > 0 {
			note = "（来源新增超过 100 条，本次只检查最近 100 条）"
		}
	}

	senders := strings.Split(t.Sender, ",")
	since := int(time.Now().Add(-24 * time.Hour).Unix())
	var ids []int
	next := last
	// Telegram 从新到旧返回。倒过来选，达到条数后留下其余新消息给下一次。
	for i := len(items) - 1; i >= 0; i-- {
		id := kit.MessageID(items[i])
		if id <= last {
			continue
		}
		next = id
		raw, ok := items[i].(*tg.Message)
		if !ok || !matchesSender(client, raw, senders, since) {
			continue
		}
		ids = append(ids, id)
		if len(ids) == t.MaxCount {
			break
		}
	}
	if len(ids) == 0 {
		t.LastSeenID = strconv.Itoa(next)
		return "没有符合条件的新消息" + note, nil, nil
	}
	// 转发与本地写入无法一起提交。先记到哪一条，未发就取消或 Telegram 明确拒绝时回退。
	// 连接中断或进程退出时保留进度，免得下一次重复转发。
	cursor := strconv.Itoa(next)
	if err := s.updateTask(t.ID, func(current *task) {
		current.Delivery, current.LastSeenID, current.PendingIDs = deliveryPrepared, cursor, ids
	}); err != nil {
		return "", ids, kit.FailWith("保存收集进度失败，未转发", err)
	}
	if ctx.Err() != nil {
		return "", ids, kit.Fail("转发前已取消，这批消息留到下次")
	}
	err = client.ForwardToTopic(ctx, from, to, ids, messageID(t.ReplyTo))
	// -503 Timeout 也可能已经发出。只有 4xx 表示明确拒绝。
	if rpc, ok := tgerr.As(err); ok && rpc.Code >= 400 && rpc.Code < 500 {
		return "", ids, kit.FailWith("转发失败"+note, err)
	}
	t.LastSeenID = cursor
	if err != nil {
		return "", ids, kit.FailWith("无法确认转发结果，这批消息不再重发"+note, err)
	}
	return fmt.Sprintf("已转发 %d 条新消息%s", len(ids), note), ids, nil
}

func extraLines(t task) []string {
	var lines []string
	if t.ReceiptTo != "" {
		lines = append(lines, "回执："+command.Code(t.ReceiptTo))
	}
	if t.Type == "collect" {
		count := "不限"
		if t.MaxCount > 0 {
			count = strconv.Itoa(t.MaxCount) + " 条"
		}
		lines = append(lines, "来源："+command.Code(t.SourceChat)+" · 发送者："+command.Code(t.Sender)+" · 每次"+count)
		for i := len(t.History) - 1; i >= max(0, len(t.History)-3); i-- {
			run := t.History[i]
			at, _ := parseMillis(run.Time)
			lines = append(lines, formatTime(at)+" · "+command.Escape(kit.OrDefault(run.Error, run.Result)))
		}
	}
	return lines
}
