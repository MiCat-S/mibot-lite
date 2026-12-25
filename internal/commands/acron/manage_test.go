package acron

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/MiCat-S/mibot-lite/internal/bot"
)

func manageCommand(t *testing.T, s *service, client *bot.Client, text string) {
	t.Helper()
	if err := s.handle(context.Background(), invocation(client, ".acron "+text, 0)); err != nil {
		t.Fatalf("%q：%v", text, err)
	}
}

func TestManageTasks(t *testing.T) {
	fake := &fakeTelegram{stored: map[int]*tg.Message{7: {ID: 7, PeerID: &tg.PeerUser{UserID: 1}, Message: "文字", Entities: []tg.MessageEntityClass{&tg.MessageEntityBold{Length: 2}}}}}
	client := fakeClient(fake)
	s, _ := testService(t)
	run := func(text string) { t.Helper(); manageCommand(t, s, client, text) }
	if err := s.handle(context.Background(), invocation(client, ".acron send 0 0 8 * * * me|7", 7)); err != nil {
		t.Fatal(err)
	}
	run("cmd 0 5 8 * * * @friend|9\n.bf")
	run("del 0 5 8 * * * me 42")
	run("off 2, 3")
	run("edit 1 2 time 08:30 21:15")
	one, two := taskByID(t, s, "1"), taskByID(t, s, "2")
	if one.Cron != "0 30 8 * * *" || two.Cron != "0 15 21 * * *" || !two.Disabled || len(s.entries) != 1 {
		t.Fatalf("批量改时间：%+v %+v %v", one, two, s.entries)
	}
	next := s.cron.Entry(s.entries["1"]).Schedule.Next(time.Date(2026, 1, 1, 8, 0, 0, 0, shanghai))
	if next.Hour() != 8 || next.Minute() != 30 {
		t.Fatalf("调度器没有更新：%s", next)
	}
	run("edit 1,2 remark 早安  问候")
	run("edit 1,2 message .checkin  add\n/sign")
	one, two = taskByID(t, s, "1"), taskByID(t, s, "2")
	if one.Message != ".checkin  add\n/sign" || two.Message != one.Message || len(decodeEntities(one.Entities)) != 0 || one.Remark != "早安  问候" || two.Remark != one.Remark {
		t.Fatalf("改内容：%+v %+v", one, two)
	}
	if err := s.handle(context.Background(), invocation(client, ".acron edit 1 message", 7)); err != nil {
		t.Fatal(err)
	}
	run("edit 1 remark -")
	run("edit 1 target @friend")
	run("edit 2 target -100100|6")
	run("edit 3 target @friend|22")
	one, two = taskByID(t, s, "1"), taskByID(t, s, "2")
	if len(decodeEntities(one.Entities)) != 1 || one.Remark != "" || one.ChatID != "42" || one.ReplyTo != "" || !one.ResolvedPeer || two.ChatID != "-100100" || two.ReplyTo != "6" || taskByID(t, s, "3").MsgID != "22" {
		t.Fatalf("改对话：%+v %+v", one, two)
	}
	run("edit 2")
	if edit := fake.edits[len(fake.edits)-1]; !strings.Contains(edit, "状态：关闭") || !strings.Contains(edit, ".checkin  add\n/sign") {
		t.Errorf("查看：%s", edit)
	}
	before := s.entries["1"]
	for _, cmd := range []string{"off 1 99", "rm 1,99", "on 2 55", "edit 1 2 time 11:30 27:50", "edit 1 2 time 09:00 08:00 07:00", "edit 1 2 message ,ac ls", "edit 1 3 target me", "edit 1 target @nobody", "edit 1 target |42", "edit 1 target me|5|6", "edit 2 cron 0 0 35 * * *", "edit 1 source me", "rm 1,1", "rm 1 abc"} {
		if err := s.handle(context.Background(), invocation(client, ".acron "+cmd, 0)); err == nil {
			t.Errorf("没有拒绝 %q", cmd)
		}
	}
	if got := taskByID(t, s, "1"); got.ChatID != "42" || got.Message != "文字" || got.Disabled || got.Cron != one.Cron || s.entries["1"] != before || len(s.entries) != 1 || !taskByID(t, s, "2").Disabled {
		t.Fatalf("错误改动了任务或调度：%+v %v", got, s.entries)
	}
	s.running["1"] = true
	if err := s.handle(context.Background(), invocation(client, ".acron edit 1 target me", 0)); err == nil {
		t.Error("执行中换了对话")
	}
	delete(s.running, "1")
	run("edit 1 2 cron 0 15 7 * * 1-5")
	run("on 2 3")
	if len(s.entries) != 3 || len(s.cron.Entries()) != 3 || taskByID(t, s, "2").Cron != "0 15 7 * * 1-5" {
		t.Fatalf("重新注册：%v", s.entries)
	}
	run("rm 1 2")
	run("del 0 0 12 * * * me 100")
	st, err := s.read()
	if err != nil || len(st.Tasks) != 2 || st.Tasks[0].ID != "3" || st.Tasks[1].ID != "4" || len(s.cron.Entries()) != 2 {
		t.Fatalf("删除后编号或调度变化：%+v %v", st, err)
	}
}

func TestListPagesAfterFilter(t *testing.T) {
	var tasks []task
	for i := 1; i <= 12; i++ {
		tasks = append(tasks, task{ID: strconv.Itoa(i), Type: "send", Cron: "0 0 8 * * *", Chat: "me", ChatID: "1", Remark: "任务#" + strconv.Itoa(i) + "#", Disabled: i == 1})
	}
	tasks = append(tasks, task{ID: "13", Type: "cmd", ChatID: "42", Remark: "不匹配"})
	s, _ := testService(t, tasks...)
	fake := &fakeTelegram{}
	client := fakeClient(fake)
	manageCommand(t, s, client, "la send")
	first := fake.edits[0]
	manageCommand(t, s, client, "ls all send 2")
	second := fake.edits[1]
	if strings.Contains(first, "任务#1#") || !strings.Contains(first, "任务#11#") || !strings.Contains(first, "下一页：.acron ls all send 2") ||
		!strings.Contains(second, "上一页：.acron ls all send 1") || !strings.Contains(second, "任务#12#") || !strings.Contains(second, "任务#1#") || strings.Contains(second, "不匹配") || strings.Contains(second, "任务#11#") {
		t.Fatalf("分页错误：%s\n%s", first, second)
	}
	for _, cmd := range []string{"ls 0", "ls 3", "ls send 1 2"} {
		if err := s.handle(context.Background(), invocation(client, ".acron "+cmd, 0)); err == nil {
			t.Errorf("没有拒绝 %q", cmd)
		}
	}
}

func TestReceipts(t *testing.T) {
	fake := &fakeTelegram{}
	client := fakeClient(fake)
	s, _ := testService(t)
	run := func(text string) { t.Helper(); manageCommand(t, s, client, text) }
	ctx := context.Background()
	run("cmd 0 0 5 * * * me 私人备注\n.bf 密码")
	run("setreceipt 1 @friend")
	run("cmd 0 0 6 * * * @nobody\n.bf")
	if taskByID(t, s, "2").ReceiptTo != "" {
		t.Fatal("单独配置成了默认回执")
	}
	s.execute(ctx, client, "1")
	texts := sent[*tg.MessagesSendMessageRequest](fake)
	if len(texts) != 2 || texts[1].Peer.(*tg.InputPeerUser).UserID != 42 || !strings.Contains(texts[1].Message, "已提交执行命令") || strings.Contains(texts[1].Message, "私人备注") || strings.Contains(texts[1].Message, "密码") {
		t.Fatalf("命令回执：%+v", texts)
	}
	run("setreceipt all -100100")
	run("del 0 0 6 * * * me 3")
	run("receipt 3")
	if taskByID(t, s, "3").ReceiptTo != "-100100" || !strings.Contains(fake.edits[len(fake.edits)-1], "-100100") {
		t.Fatal("没有继承默认回执")
	}
	s.execute(ctx, client, "2")
	texts = sent[*tg.MessagesSendMessageRequest](fake)
	if len(texts) != 3 || texts[2].Peer.(*tg.InputPeerChannel).ChannelID != 100 || !strings.Contains(texts[2].Message, "找不到对话") {
		t.Fatalf("失败回执：%+v", texts)
	}
	run("setreceipt 3 off")
	s.execute(ctx, client, "3")
	if len(sent[*tg.MessagesSendMessageRequest](fake)) != 3 {
		t.Fatal("关闭后仍发回执")
	}
	run("setreceipt 3 me")
	fake.sendErr = tgerr.New(400, "CHAT_WRITE_FORBIDDEN")
	s.execute(ctx, client, "3")
	if got := taskByID(t, s, "3"); got.Delivery != deliverySent || got.LastError != "" || got.LastResult == "" {
		t.Errorf("回执失败影响执行结果：%+v", got)
	}
	run("setreceipt all off")
	st, err := s.read()
	if err != nil || st.DefaultReceiptTo != "" {
		t.Fatalf("默认回执没关：%+v %v", st, err)
	}
	for _, job := range st.Tasks {
		if job.ReceiptTo != "" {
			t.Errorf("没关：%+v", job)
		}
	}
}
