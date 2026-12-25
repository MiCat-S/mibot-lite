package acron

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
)

// taskIDs 读开头的一串 ID，返回值中的下标指向 edit 的字段名。
func taskIDs(inv *command.Invocation) ([]string, int, error) {
	var ids []string
	i := 1
	for ; i < len(inv.Args); i++ {
		parts := strings.Split(strings.ReplaceAll(inv.Arg(i), "，", ","), ",")
		if !kit.IsDigits(parts[0]) {
			break
		}
		// 也收「1, 2」这种逗号后面留空格的写法。
		if parts[len(parts)-1] == "" && kit.IsDigits(strings.SplitN(inv.Arg(i+1), ",", 2)[0]) {
			parts = parts[:len(parts)-1]
		}
		for _, id := range parts {
			if !kit.IsDigits(id) || slices.Contains(ids, id) {
				return nil, 0, kit.Fail("任务 ID 请用空格或逗号分隔，不要重复")
			}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, 0, kit.Usage(inv.Prefix, "acron "+inv.Arg(0)+" ID [ID…]")
	}
	return ids, i, nil
}

func (s *service) manage(ctx context.Context, inv *command.Invocation, action string) error {
	ids, fieldAt, err := taskIDs(inv)
	if err != nil {
		return err
	}
	field := strings.ToLower(inv.Arg(fieldAt))
	if action == "edit" && field == "" {
		return s.inspect(ctx, inv, ids)
	}
	var edit taskEdit
	if action == "edit" {
		edit, err = s.prepareEdit(ctx, inv, field, fieldAt, len(ids))
		if err != nil {
			return err
		}
	} else if field != "" {
		return kit.Fail("任务 ID 请用空格或逗号分隔")
	}

	changed, err := s.change(inv, ids, action, edit)
	if err != nil {
		return err
	}
	verb := map[string]string{"rm": "删除", "on": "开启", "off": "关闭", "edit": "修改"}[action]
	lines := []string{"✅ 已" + verb + "定时任务 " + command.Code(strings.Join(ids, "、"))}
	for _, t := range changed {
		if len(ids) > 1 {
			lines = append(lines, "", "ID："+command.Code(t.ID))
		}
		if !t.Disabled {
			if next, ok := nextRun(t.Cron, time.Now()); ok {
				lines = append(lines, "下次执行："+formatTime(next))
			}
		}
		lines = append(lines, "复制："+copyHTML(t, inv.Prefix))
	}
	return inv.EditPages(ctx, command.HTMLPages(strings.Join(lines, "\n"), command.PageLimit))
}

func (s *service) inspect(ctx context.Context, inv *command.Invocation, ids []string) error {
	st, err := s.read()
	if err != nil {
		return err
	}
	var details []string
	for _, id := range ids {
		i := st.find(id)
		if i < 0 {
			return notFound(inv, id)
		}
		t := st.Tasks[i]
		lines := taskLines(t, inv.Prefix, chatLabel(inv.Client, t), time.Now())
		lines = append(lines, "状态："+kit.OnOffText(!t.Disabled), "时间："+command.Code(t.Cron))
		if t.Type == "send" {
			lines = append(lines, "文字："+command.Code(t.Message))
		}
		if t.ReceiptTo == "" {
			lines = append(lines, "回执：关闭")
		}
		details = append(details, strings.Join(lines, "\n"))
	}
	return inv.EditPages(ctx, command.HTMLPages(strings.Join(details, "\n\n"), command.PageLimit))
}

// change 在同一次写入中更新所有任务。和 fire 共用 mu，任务正在运行时不能换掉
// 它的目标或来源，否则刚跑完的结果和进度会写给新对话。联网的准备工作在锁外做。
func (s *service) change(inv *command.Invocation, ids []string, action string, edit taskEdit) ([]task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var changed []task
	schedules := make(map[string]cron.Schedule)
	err := s.store.Update(func(st *state) error {
		for n, id := range ids {
			i := st.find(id)
			if i < 0 {
				return notFound(inv, id)
			}
			t := &st.Tasks[i]
			previous := t.Cron
			switch action {
			case "rm":
				st.Tasks = slices.Delete(st.Tasks, i, i+1)
				schedules[id] = nil
				continue
			case "off":
				t.Disabled = true
				schedules[id] = nil
				continue
			case "on":
				t.Disabled = false
			case "edit":
				if s.running[id] {
					return kit.Failf("定时任务 %s 正在执行，请稍后再改", id)
				}
				if err := edit(t, n); err != nil {
					return err
				}
				if t.Type == "collect" && t.SourceChatID == t.ChatID {
					return kit.Fail("收集来源和目标不能是同一个对话")
				}
			}
			if action == "on" || previous != t.Cron {
				schedule, err := parseCron(t.Cron)
				if err != nil {
					return kit.Failf("定时任务 %s 的 Cron 表达式无效", id)
				}
				if !t.Disabled {
					schedules[id] = schedule
				}
			}
			changed = append(changed, *t)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for id, schedule := range schedules {
		s.scheduleLocked(id, schedule)
	}
	return changed, nil
}

type taskEdit func(*task, int) error

func (s *service) prepareEdit(ctx context.Context, inv *command.Invocation, field string, fieldAt, count int) (taskEdit, error) {
	value := strings.TrimSpace(inv.RawAfter(fieldAt + 1))
	if value == "" && field != "message" {
		return nil, kit.Fail("请写上要改成的值")
	}
	switch field {
	case "time", "cron":
		return editTimes(strings.Fields(value), count)
	case "remark":
		if value == "-" {
			value = ""
		}
		return func(t *task, _ int) error {
			t.Remark = value
			return nil
		}, nil
	case "target", "chat":
		chat, reply := splitTarget(value)
		if len(strings.Fields(value)) != 1 || chat == "" || (reply != "" && messageID(reply) == 0) {
			return nil, kit.Fail("请写一个对话，后面可以加「|消息 ID」或「|话题 ID」")
		}
		_, id, err := resolveChat(ctx, inv.Client, chat, "")
		if err != nil {
			return nil, err
		}
		return func(t *task, _ int) error {
			switch t.Type {
			case "pin", "unpin", "del":
				if reply == "" {
					return kit.Fail("删除单条、置顶、取消置顶改目标时要写「对话|消息 ID」")
				}
				t.MsgID, t.ReplyTo = reply, ""
			case "del_re":
				if reply != "" {
					return kit.Fail("正则删除请只写对话，不加消息 ID")
				}
			default:
				t.ReplyTo = reply
			}
			t.Chat, t.ChatID, t.ResolvedPeer = chat, id, true
			t.Display = chatLabel(inv.Client, *t)
			return nil
		}, nil
	case "message":
		content := task{Message: value}
		if value == "" {
			if err := fillSend(ctx, inv, &content); err != nil {
				return nil, err
			}
		}
		return func(t *task, _ int) error {
			switch t.Type {
			case "send":
				t.Entities = content.Entities
			case "cmd":
				if value == "" || s.invokesSelf(value) {
					return kit.Failf("请直接写命令，不能定时执行 %sacron", inv.Prefix)
				}
			default:
				return kit.Fail("只有 send 和 cmd 能改内容")
			}
			t.Message = content.Message
			return nil
		}, nil
	case "source", "sender", "count":
		return editCollect(ctx, inv.Client, field, value)
	}
	return nil, kit.Failf("没有字段 %s，%shelp acron 看用法", field, inv.Prefix)
}

// 每个时间按一个 HH:MM 或六段 Cron 解析。只有时间按位置分配，文字里的空格原样保留。
func editTimes(fields []string, count int) (taskEdit, error) {
	var expressions []string
	for len(fields) > 0 {
		var expression string
		if clock, err := time.Parse("15:04", fields[0]); err == nil {
			expression = fmt.Sprintf("0 %d %d * * *", clock.Minute(), clock.Hour())
			fields = fields[1:]
		} else if len(fields) >= 6 {
			expression = strings.Join(fields[:6], " ")
			fields = fields[6:]
		} else {
			return nil, kit.Fail("时间请写 HH:MM 或六段 Cron")
		}
		expressions = append(expressions, expression)
	}
	if len(expressions) != 1 && len(expressions) != count {
		return nil, kit.Fail("请写一个共用时间，或按任务 ID 的顺序各写一个时间")
	}
	return func(t *task, n int) error {
		if len(expressions) == 1 {
			n = 0
		}
		t.Cron = expressions[n]
		return nil
	}, nil
}

func (s *service) receipt(ctx context.Context, inv *command.Invocation) error {
	id, value := inv.Arg(1), inv.Arg(2)
	all := strings.EqualFold(id, "all")
	if (!all && !kit.IsDigits(id)) || len(inv.Args) > 3 {
		return kit.Usage(inv.Prefix, "acron setreceipt ID|all [对话|off]")
	}
	label := "定时任务 " + command.Code(id) + " 的回执"
	if all {
		label = "默认回执"
	}
	if value == "" {
		st, err := s.read()
		if err != nil {
			return err
		}
		dest := st.DefaultReceiptTo
		if !all {
			i := st.find(id)
			if i < 0 {
				return notFound(inv, id)
			}
			dest = st.Tasks[i].ReceiptTo
		}
		return inv.Edit(ctx, label+"："+command.Code(kit.OrDefault(dest, "关闭")))
	}
	dest := ""
	if !strings.EqualFold(value, "off") {
		_, resolved, err := resolveChat(ctx, inv.Client, value, "")
		if err != nil {
			return err
		}
		dest = resolved
		if dest == strconv.FormatInt(inv.Client.SelfID(), 10) {
			dest = "me"
		}
	}
	err := s.store.Update(func(st *state) error {
		if all {
			st.DefaultReceiptTo = dest
			for i := range st.Tasks {
				st.Tasks[i].ReceiptTo = dest
			}
			return nil
		}
		i := st.find(id)
		if i < 0 {
			return notFound(inv, id)
		}
		st.Tasks[i].ReceiptTo = dest
		return nil
	})
	if err != nil {
		return err
	}
	if all {
		label = "现有和新任务的回执"
	}
	return inv.Edit(ctx, "✅ "+label+"："+command.Code(kit.OrDefault(dest, "关闭")))
}
