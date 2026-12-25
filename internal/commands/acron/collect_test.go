package acron

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/MiCat-S/mibot-lite/internal/store"
)

func collectedMessage(id int, sender int64) *tg.Message {
	return &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: 100}, FromID: &tg.PeerUser{UserID: sender}, Date: int(time.Now().Unix()), Message: "消息正文"}
}

func TestCollectNewOnlyAndRestart(t *testing.T) {
	ctx := context.Background()
	fake := &fakeTelegram{history: []*tg.Message{collectedMessage(10, 42)}}
	client := fakeClient(fake)
	dest := &tg.Channel{ID: 200, AccessHash: 8, Title: "接收群", Megagroup: true, Forum: true}
	client.Peers().RememberChats([]tg.ChatClass{dest})
	s, _ := testService(t)
	run := func(text string) { t.Helper(); manageCommand(t, s, client, text) }
	run("setreceipt all me")
	run("collect 0 0 8 * * * -100200|9 -100100 @friend,43 2 每日 收集")
	got := taskByID(t, s, "1")
	if got.LastSeenID != "10" || got.MaxCount != 2 || got.Sender != "42,43" || got.SourceChatID != "-100100" || got.Remark != "每日 收集" || got.ReceiptTo != "me" ||
		copyCommand(got, ".") != ".acron collect 0 0 8 * * * -100200|9 -100100 42,43 2 每日 收集" {
		t.Fatalf("收集设置：%+v", got)
	}
	older := collectedMessage(11, 42)
	older.Date -= 25 * 3600
	fake.history = append(fake.history, older, collectedMessage(12, 44), collectedMessage(13, 42), collectedMessage(14, 43), collectedMessage(15, 42))
	run("edit 1 source -100100")
	s.execute(ctx, client, "1")
	forwards := sent[*tg.MessagesForwardMessagesRequest](fake)
	if len(forwards) != 1 || !slices.Equal(forwards[0].ID, []int{13, 14}) || forwards[0].TopMsgID != 9 || forwards[0].FromPeer.(*tg.InputPeerChannel).ChannelID != 100 {
		t.Fatalf("第一批：%+v，任务：%+v", forwards, taskByID(t, s, "1"))
	}
	// 新建 Store 从磁盘恢复，检查上限之外的消息不会丢，也不会拿旧消息凑数。
	s = newService(nil, discard, store.New(s.store.Path(), defaults), s.registry, nil)
	client = fakeClient(fake)
	client.Peers().RememberChats([]tg.ChatClass{dest})
	if got := taskByID(t, s, "1"); got.LastSeenID != "14" || len(got.History) != 1 || !slices.Equal(got.History[0].IDs, []int{13, 14}) {
		t.Fatalf("重启后：%+v", got)
	}
	s.execute(ctx, client, "1")
	s.execute(ctx, client, "1")
	forwards = sent[*tg.MessagesForwardMessagesRequest](fake)
	if len(forwards) != 2 || !slices.Equal(forwards[1].ID, []int{15}) {
		t.Fatalf("第二批：%+v", forwards)
	}
	if got := taskByID(t, s, "1"); got.LastSeenID != "15" || len(got.History) != 3 || !strings.Contains(got.LastResult, "没有符合") {
		t.Fatalf("空轮：%+v", got)
	}
	texts := sent[*tg.MessagesSendMessageRequest](fake)
	if len(texts) != 3 || !strings.Contains(texts[0].Message, "源消息 ID：13, 14") || strings.Contains(texts[0].Message, "消息正文") || !strings.Contains(texts[2].Message, "没有符合") {
		t.Fatalf("回执：%+v", texts)
	}
	run("la collect")
	if edit := fake.edits[len(fake.edits)-1]; !strings.Contains(edit, "已转发 2 条") || !strings.Contains(edit, "已转发 1 条") || strings.Count(edit, "没有符合") != 1 {
		t.Errorf("历史：%s", edit)
	}
	fake.history = []*tg.Message{collectedMessage(20, 42)}
	run("edit 1 source @friend")
	run("edit 1 sender *")
	run("edit 1 count 0")
	if got := taskByID(t, s, "1"); got.SourceChatID != "42" || got.LastSeenID != "20" || got.Sender != "*" || got.MaxCount != 0 || len(got.History) != 3 {
		t.Fatalf("换来源：%+v", got)
	}
	for _, cmd := range []string{"edit 1 target @friend", "edit 1 source -100200", "edit 1 count -1", "edit 1 sender *,42", "edit 1 sender @missing", "collect 0 0 8 * * * me me *", "collect 0 0 8 * * * me @friend 1,2,3,4,5,6", "collect 0 0 8 * * * me @friend * 101", "collect 0 0 8 * * * me @missing *"} {
		if err := s.handle(ctx, invocation(client, ".acron "+cmd, 0)); err == nil {
			t.Errorf("没有拒绝 %q", cmd)
		}
	}
}

func TestCollectPeopleAndScanLimit(t *testing.T) {
	fake := &fakeTelegram{users: []tg.UserClass{friend, &tg.User{ID: 77, Bot: true}}}
	client := fakeClient(fake)
	s, _ := testService(t)
	manageCommand(t, s, client, "collect 0 0 8 * * * me -100100 * 每天")
	for i := 1; i <= 101; i++ {
		fake.history = append(fake.history, collectedMessage(i, 77))
	}
	fake.history[2].FromID = &tg.PeerChannel{ChannelID: 100}
	fake.history[3].FromID = &tg.PeerUser{UserID: 42}
	fake.history[3].Date -= 48 * 3600
	fake.history[4].FromID = &tg.PeerUser{UserID: 42}
	s.execute(context.Background(), client, "1")
	forwards := sent[*tg.MessagesForwardMessagesRequest](fake)
	got := taskByID(t, s, "1")
	if len(forwards) != 1 || !slices.Equal(forwards[0].ID, []int{4, 5}) || !strings.Contains(got.LastResult, "100 条") || got.LastSeenID != "101" {
		t.Fatalf("真人和扫描范围：%+v", got)
	}
}

func TestCollectFailureAndInterruption(t *testing.T) {
	ctx := context.Background()
	fake := &fakeTelegram{}
	client := fakeClient(fake)
	s, _ := testService(t)
	manageCommand(t, s, client, "collect 0 0 8 * * * me -100100 42")
	manageCommand(t, s, client, "setreceipt 1 me")
	fake.history = []*tg.Message{collectedMessage(1, 42)}
	fake.forwardErr = tgerr.New(400, "CHAT_WRITE_FORBIDDEN")
	s.execute(ctx, client, "1")
	if got := taskByID(t, s, "1"); got.LastSeenID != "0" || !strings.Contains(got.LastError, "CHAT_WRITE_FORBIDDEN") {
		t.Fatalf("明确拒绝没有回退：%+v", got)
	}
	fake.forwardErr = context.DeadlineExceeded
	s.execute(ctx, client, "1")
	if got := taskByID(t, s, "1"); got.LastSeenID != "1" || !strings.Contains(got.LastError, "不再重发") {
		t.Fatalf("结果不明：%+v", got)
	}
	fake.forwardErr = nil
	s.execute(ctx, client, "1")
	if len(sent[*tg.MessagesForwardMessagesRequest](fake)) != 2 {
		t.Fatal("不确定是否成功时重复转发")
	}
	// 2 转发时进程中断。重启后不要再发 2，也不能耽搁新来的 3。
	fake.history = append(fake.history, collectedMessage(2, 42), collectedMessage(3, 42))
	if err := s.updateTask("1", func(job *task) {
		job.Delivery = deliveryPrepared
		job.LastSeenID = "2"
		job.PendingIDs = []int{2}
		job.History = make([]runRecord, 20)
	}); err != nil {
		t.Fatal(err)
	}
	s = newService(nil, discard, store.New(s.store.Path(), defaults), s.registry, nil)
	s.execute(ctx, client, "1")
	if got := taskByID(t, s, "1"); got.LastSeenID != "3" || len(got.History) != 20 || !strings.Contains(got.History[19].Result, "上次执行中断") ||
		len(got.PendingIDs) != 0 || !slices.Equal(got.History[19].IDs, []int{3}) || got.Delivery != deliverySent {
		t.Fatalf("中断后：%+v", got)
	}
	s.execute(ctx, client, "1")
	texts := sent[*tg.MessagesSendMessageRequest](fake)
	forwards := sent[*tg.MessagesForwardMessagesRequest](fake)
	if len(forwards) != 3 || !slices.Equal(forwards[2].ID, []int{3}) || len(texts) != 5 ||
		!strings.Contains(texts[3].Message, "可能有一批没转发（源消息 ID：2）") || !strings.Contains(texts[3].Message, "本次：已转发 1 条") ||
		strings.Contains(texts[4].Message, "上次执行中断") {
		t.Fatalf("重启后：%+v", texts)
	}
}

func TestCollectNegativeTimeout(t *testing.T) {
	fake := &fakeTelegram{forwardErr: tgerr.New(-503, "Timeout")}
	client := fakeClient(fake)
	s, _ := testService(t)
	manageCommand(t, s, client, "collect 0 0 8 * * * me -100100 42")
	fake.history = []*tg.Message{collectedMessage(6, 42)}
	s.execute(t.Context(), client, "1")
	if got := taskByID(t, s, "1"); got.LastSeenID != "6" || !strings.Contains(got.LastError, "无法确认") {
		t.Fatalf("负数超时被当成拒绝：%+v", got)
	}
	fake.forwardErr = nil
	s.execute(t.Context(), client, "1")
	if len(sent[*tg.MessagesForwardMessagesRequest](fake)) != 1 {
		t.Error("超时后重复转发")
	}
}

func TestCollectCanceledBeforeForward(t *testing.T) {
	fake := &fakeTelegram{}
	client := fakeClient(fake)
	s, _ := testService(t)
	manageCommand(t, s, client, "collect 0 0 8 * * * me -100100 42")
	fake.history = []*tg.Message{collectedMessage(6, 42)}
	// 假 Telegram 即使任务已经取消也会返回历史，以便检查转发前的取消处理。
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.execute(ctx, client, "1")
	if got := taskByID(t, s, "1"); got.LastSeenID != "0" || len(got.PendingIDs) != 0 || !strings.Contains(got.LastError, "转发前已取消") || len(sent[*tg.MessagesForwardMessagesRequest](fake)) != 0 {
		t.Fatalf("取消后仍然转发或推进进度：%+v", got)
	}
	s.execute(t.Context(), client, "1")
	if len(sent[*tg.MessagesForwardMessagesRequest](fake)) != 1 {
		t.Error("下次执行漏掉未转发的消息")
	}
}

func TestCollectExactly100WithIDGaps(t *testing.T) {
	fake := &fakeTelegram{}
	client := fakeClient(fake)
	s, _ := testService(t)
	manageCommand(t, s, client, "collect 0 0 8 * * * me -100100 42")
	for i := 1; i <= 100; i++ {
		fake.history = append(fake.history, collectedMessage(i*2, 42))
	}
	s.execute(t.Context(), client, "1")
	if got := taskByID(t, s, "1"); got.LastSeenID != "200" || strings.Contains(got.LastResult, "超过") || len(got.History[0].IDs) != 100 {
		t.Fatalf("把 ID 空号当成漏收：%+v", got)
	}
}

func TestCollectSourceReassigned(t *testing.T) {
	fake := &fakeTelegram{}
	s, _ := testService(t, task{ID: "1", Type: "collect", Chat: "me", SourceChat: "@friend", SourceChatID: "43", Sender: "*", LastSeenID: "19"})
	s.execute(t.Context(), fakeClient(fake), "1")
	if got := taskByID(t, s, "1"); got.LastSeenID != "19" || !strings.Contains(got.LastError, "edit 1 source") || len(sent[*tg.MessagesGetHistoryRequest](fake)) != 0 {
		t.Fatalf("来源变更后不应读消息：%+v", got)
	}
}
