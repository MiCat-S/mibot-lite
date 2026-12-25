package autoextend

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gotd/td/tg"

	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
)

// schedule 每 30 秒看一遍：到点的去点，没到点的每 10 分钟扫一次对话。
func (s *service) schedule(ctx context.Context, client *bot.Client) {
	for {
		s.tick(ctx, client, time.Now())
		if kit.Sleep(ctx, tickEvery) != nil {
			return
		}
	}
}

func (s *service) tick(ctx context.Context, client *bot.Client, now time.Time) {
	// 先拿锁再读设置：拿着锁的时候没人能改，下面用到的设置就不会过期。
	if !s.tryLock() {
		return
	}
	defer s.unlock()
	doc, err := s.store.Read()
	if err != nil {
		client.Logger().Warn("autoextend.load_failed", "error", err.Error())
		return
	}
	milli := now.UnixMilli()
	for _, item := range doc.Targets {
		if !item.Enabled || ctx.Err() != nil {
			continue
		}
		current := item.State
		switch {
		case current.NextClickAt != 0 && milli >= current.NextClickAt:
			if milli-current.LastAttemptAt < retryEvery.Milliseconds() {
				continue
			}
			if current.ShutdownAt != 0 && milli > current.ShutdownAt+giveUpAfter.Milliseconds() {
				if milli-current.NoticeAt > giveUpNotice.Milliseconds() {
					current.NoticeAt = milli
					_ = s.save(client, item.ID, current)
					s.receipt(ctx, client, fmt.Sprintf("❌ 自动延长 %s 已停止重试：关机 3 天后还没点上按钮，请手动处理", item.ID))
				}
				continue
			}
			s.attempt(ctx, client, item, "自动", false, now)
		case milli-current.LastScanAt >= scanEvery.Milliseconds():
			s.scan(ctx, client, item, "定期扫描", now)
		}
	}
}

// view 是从对话里读出来的东西。
type view struct {
	notices int
	// button 是最新一条带延长按钮的通知，data 是按钮的回调数据。
	button *tg.Message
	data   []byte
	label  string
	// shutdown 是认出来的关机时间：「已延长」的消息优先，其次是提到到期或关机的。
	shutdown int64
	// confirmations 是现有的「已延长」消息，ID → 正文。点完之后要看到新的或改过的，才算这次成功。
	confirmations map[int]string
}

// inspect 读 messages（新的在前，只含对方发的）里带关键词的通知。
func inspect(item target, messages []*tg.Message) view {
	result := view{confirmations: map[int]string{}}
	var timeSource string
	for _, message := range messages {
		text := message.Message
		if !strings.Contains(text, item.Keyword) {
			continue
		}
		result.notices++
		if result.button == nil {
			if data, label, ok := findButton(message, item.ButtonText); ok {
				result.button, result.data, result.label = message, data, label
			}
		}
		if strings.Contains(text, extendedWord) {
			result.confirmations[message.ID] = text
			if result.shutdown == 0 {
				result.shutdown = parseShutdown(text)
			}
		} else if timeSource == "" && timeWords.MatchString(text) {
			timeSource = text
		}
	}
	if result.shutdown == 0 && timeSource != "" {
		result.shutdown = parseShutdown(timeSource)
	}
	return result
}

// findButton 在内联键盘里找文字含 word 的回调按钮。
func findButton(message *tg.Message, word string) ([]byte, string, bool) {
	markup, ok := message.ReplyMarkup.(*tg.ReplyInlineMarkup)
	if !ok {
		return nil, "", false
	}
	for _, row := range markup.Rows {
		for _, button := range row.Buttons {
			callback, ok := button.Type.(*tg.InlineButtonTypeCallback)
			if ok && strings.Contains(button.Text, word) {
				return callback.Data, button.Text, true
			}
		}
	}
	return nil, "", false
}

// clickAt 是关机前 lead 分钟；已经过了就是现在。
func clickAt(shutdown, now int64, lead int) int64 {
	return max(shutdown-int64(lead)*time.Minute.Milliseconds(), now)
}

// observe 按读到的关机时间排下一次点击。关机时间只往后改：延长成功后按时长推算出的关机时间，
// 不能被对话里还留着的旧通知改回去，不然马上又会点一次。没认出时间但按钮已经在了，就尽快点。
func observe(current *state, item target, seen view, now int64) {
	if seen.shutdown > current.ShutdownAt && seen.shutdown > now-int64(item.ExtendHours)*time.Hour.Milliseconds() {
		current.ShutdownAt = seen.shutdown
		current.NextClickAt = clickAt(seen.shutdown, now, item.LeadMinutes)
		return
	}
	if current.NextClickAt == 0 && seen.button != nil {
		current.NextClickAt = now
	}
}

// scan 只读不点：读一遍对话，更新关机时间和下次点击时间。
func (s *service) scan(ctx context.Context, client *bot.Client, item target, source string, now time.Time) {
	current := item.State
	current.LastScanAt = now.UnixMilli()
	messages, err := s.read(ctx, client, item, historySize)
	if err != nil {
		client.Logger().Warn("autoextend.scan_failed", "target", item.ID, "error", err.Error())
		current.ScanResult = source + "：" + brief(err)
		_ = s.save(client, item.ID, current)
		return
	}
	seen := inspect(item, messages)
	observe(&current, item, seen, now.UnixMilli())
	result := fmt.Sprintf("%s：通知 %d 条，", source, seen.notices)
	if seen.button != nil {
		result += "延长按钮在消息 " + fmt.Sprint(seen.button.ID) + "「" + seen.label + "」"
	} else {
		result += "暂无延长按钮"
	}
	current.ScanResult = result
	_ = s.save(client, item.ID, current)
}

// attempt 点一次延长按钮。force 是手动的 clicknow：不管有没有到点、刚才点没点过。
// 返回成没成功和给人看的结果。
func (s *service) attempt(ctx context.Context, client *bot.Client, item target, source string, force bool, now time.Time) (bool, string) {
	milli := now.UnixMilli()
	current := item.State
	// 先记下尝试时间再动手，点到一半重启也不会马上又点；记不下就这次先不点。
	current.LastAttemptAt = milli
	if err := s.save(client, item.ID, current); err != nil {
		return false, "存不了运行状态，这次先不点"
	}
	finish := func(ok bool, message string) (bool, string) {
		current.Result = formatTime(milli) + " " + source + "：" + message
		if !ok && !force && current.ShutdownAt != 0 && milli > current.ShutdownAt && milli-current.NoticeAt > failureNotice.Milliseconds() {
			current.NoticeAt = milli
			s.receipt(ctx, client, fmt.Sprintf("❌ 自动延长 %s 还没成功（已过关机时间 %s）：%s。还会继续重试，看到的话也手动点一下",
				item.ID, formatTime(current.ShutdownAt), message))
		}
		_ = s.save(client, item.ID, current)
		return ok, message
	}
	messages, err := s.read(ctx, client, item, historySize)
	if err != nil {
		client.Logger().Warn("autoextend.read_failed", "target", item.ID, "error", err.Error())
		return finish(false, brief(err))
	}
	// 点之前先看一眼：上次点完没等到确认就重启了的话，机器人可能已经延长过了。
	seen := inspect(item, messages)
	observe(&current, item, seen, milli)
	if !force && current.NextClickAt > milli {
		return finish(true, "机器人那边已经延长过了，关机时间 "+formatTime(current.ShutdownAt))
	}
	if seen.button == nil {
		return finish(false, "还没找到延长按钮，到期通知可能还没来")
	}
	key := fmt.Sprintf("%d:%d", seen.button.ID, seen.button.EditDate)
	if !force && key == current.ClickedKey && milli-current.ClickedAt < reclickAfter.Milliseconds() {
		return finish(false, "刚点过这个按钮，等机器人确认")
	}
	if s.a != nil && s.a.Registry != nil {
		done, ok := s.a.Registry.Track()
		if !ok {
			return finish(false, "正在更新，稍后再试")
		}
		defer done()
	}
	peer, err := s.peer(ctx, client, item)
	if err != nil {
		return finish(false, brief(err))
	}
	request := &tg.MessagesGetBotCallbackAnswerRequest{Peer: peer, MsgID: seen.button.ID}
	request.SetData(seen.data)
	answer, err := client.API().MessagesGetBotCallbackAnswer(ctx, request)
	if err != nil && !isTimeout(err) {
		client.Logger().Warn("autoextend.click_failed", "target", item.ID, "error", err.Error())
		return finish(false, brief(kit.FailWith("点按钮失败", err)))
	}
	current.ClickedKey, current.ClickedAt = key, milli
	_ = s.save(client, item.ID, current)
	reply := ""
	if answer != nil {
		reply = answer.Message
	}
	confirmed := strings.Contains(reply, extendedWord) || strings.Contains(reply, "成功")
	var readErr error
	if !strings.Contains(reply, extendedWord) {
		var text string
		var found bool
		if text, found, readErr = s.awaitConfirmation(ctx, client, item, seen.confirmations); found {
			reply, confirmed = text, true
		}
	}
	if !confirmed {
		if readErr != nil {
			return finish(false, "按钮已点，没等到机器人确认（"+brief(readErr)+"），下次扫描再核对")
		}
		return finish(false, "按钮已点，没等到机器人确认，下次扫描再核对")
	}
	shutdown := parseShutdown(reply)
	if shutdown <= milli {
		shutdown = milli + int64(item.ExtendHours)*time.Hour.Milliseconds()
	}
	current.ShutdownAt, current.NextClickAt, current.NoticeAt = shutdown, clickAt(shutdown, milli, item.LeadMinutes), 0
	message := "已延长，关机时间延到 " + formatTime(shutdown) + "，下次 " + formatTime(current.NextClickAt) + " 再点"
	// 先存好新的计划再发回执：回执发得慢或者失败，都不影响下一次。
	ok, result := finish(true, message)
	s.receipt(ctx, client, "✅ 自动延长 "+item.ID+" "+message)
	return ok, result
}

// awaitConfirmation 等机器人发出新的、或者改出不一样的「已延长」消息。没等到时返回最后一次读对话的错误。
func (s *service) awaitConfirmation(ctx context.Context, client *bot.Client, item target, before map[int]string) (string, bool, error) {
	deadline := time.Now().Add(confirmWait)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := kit.Sleep(ctx, confirmEvery); err != nil {
			return "", false, err
		}
		messages, err := s.read(ctx, client, item, 10)
		if err != nil {
			lastErr = err
			continue
		}
		lastErr = nil
		for _, message := range messages {
			text := message.Message
			if strings.Contains(text, item.Keyword) && strings.Contains(text, extendedWord) {
				if old, known := before[message.ID]; !known || old != text {
					return text, true, nil
				}
			}
		}
	}
	return "", false, lastErr
}

// read 读和机器人对话里最近 limit 条对方发的消息，新的在前。
func (s *service) read(ctx context.Context, client *bot.Client, item target, limit int) ([]*tg.Message, error) {
	peer, err := s.peer(ctx, client, item)
	if err != nil {
		return nil, err
	}
	result, err := client.API().MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: limit})
	if err != nil {
		return nil, kit.FailWith("读不到和机器人的对话", err)
	}
	all, _ := client.Unpack(result)
	var messages []*tg.Message
	for _, entry := range all {
		if message, ok := entry.(*tg.Message); ok && !message.Out {
			messages = append(messages, message)
		}
	}
	return messages, nil
}

// peer 优先用记下的 ID；缓存里查不到再按添加时写的重新解析。用户名可能换了主人：
// 解析出来的不是记下的那个，就不认，免得点到别人的按钮；只有原来没记下 ID 时才记回去。
func (s *service) peer(ctx context.Context, client *bot.Client, item target) (tg.InputPeerClass, error) {
	if item.ChatID != "" {
		if peer, err := client.InputPeerFromChatID(item.ChatID); err == nil {
			return peer, nil
		}
	}
	peer, err := client.ResolveTarget(ctx, item.Bot)
	if err != nil {
		return nil, kit.FailWith("找不到机器人 "+item.Bot, err)
	}
	id := bot.InputPeerID(peer)
	if item.ChatID != "" && id != item.ChatID {
		return nil, kit.Failf("%s 现在不是添加时的那个机器人了，确认后删掉重新添加", item.Bot)
	}
	if item.ChatID == "" && id != "" {
		if err := s.store.Update(func(doc *document) error {
			if index, ok := doc.find(item.ID); ok {
				doc.Targets[index].ChatID = id
			}
			return nil
		}); err != nil {
			client.Logger().Warn("autoextend.save_failed", "error", err.Error())
		}
	}
	return peer, nil
}

// brief 是错误给人看的那句话，不带原始的英文错误。
func brief(err error) string {
	if text, ok := kit.IsUserError(err); ok {
		return text
	}
	return command.Brief(err)
}

// save 只替换运行状态；目标已经删了就不存。
func (s *service) save(client *bot.Client, id string, current state) error {
	err := s.store.Update(func(doc *document) error {
		if index, ok := doc.find(id); ok {
			doc.Targets[index].State = current
		}
		return nil
	})
	if err != nil {
		client.Logger().Warn("autoextend.save_failed", "error", err.Error())
	}
	return err
}

// receipt 把结果发到收藏夹。
func (s *service) receipt(ctx context.Context, client *bot.Client, text string) {
	if _, err := client.SendText(ctx, &tg.InputPeerSelf{}, text, bot.SendOptions{}); err != nil {
		client.Logger().Warn("autoextend.receipt_failed", "error", err.Error())
	}
}
