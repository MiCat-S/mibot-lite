package domain

import (
	"context"
	"fmt"
	"time"

	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
)

// schedule 启动时和每个整分钟看一次：过了 12:30 当天还没检查过就检查。
// 12:30 服务没在跑的话，回来后当天补上。
func (s *service) schedule(ctx context.Context, client *bot.Client) {
	for {
		s.check(ctx, client, time.Now())
		now := time.Now()
		if kit.Sleep(ctx, now.Truncate(time.Minute).Add(time.Minute).Sub(now)) != nil {
			return
		}
	}
}

// check 是每天一次的检查。没有要提醒的、或者提醒关了，也记下今天检查过，免得每分钟再看；
// 提醒发不出去就不记，过 30 分钟再试。
func (s *service) check(ctx context.Context, client *bot.Client, now time.Time) {
	local := now.In(shanghai)
	if local.Hour()*60+local.Minute() < checkMinute {
		return
	}
	s.mu.Lock()
	waiting := now.Before(s.retryAt)
	s.mu.Unlock()
	if waiting {
		return
	}
	day := local.Format(isoDate)
	doc, err := s.store.Read()
	if err != nil {
		client.Logger().Warn("domain.load_failed", "error", err.Error())
		return
	}
	if doc.LastCheckDate == day {
		return
	}
	var due []record
	for _, item := range doc.Domains {
		if item.due(day) {
			due = append(due, item)
		}
	}
	sent := len(due) > 0 && doc.ReceiptTo != "off"
	if sent {
		// 发提醒时挡住自动更新，免得发到一半重启、又没记下检查过，回来再发一遍。
		if s.a != nil && s.a.Registry != nil {
			done, ok := s.a.Registry.Track()
			if !ok {
				return
			}
			defer done()
		}
		if err := deliver(ctx, client, doc.ReceiptTo, reminder(due, doc.Domains, day, s.prefix())); err != nil {
			client.Logger().Warn("domain.notify_failed", "to", receiptLabel(doc.ReceiptTo), "error", err.Error())
			s.mu.Lock()
			s.retryAt = now.Add(retryAfter)
			s.mu.Unlock()
			return
		}
	}
	err = s.store.Update(func(current *document) error {
		current.LastCheckDate = day
		if !sent {
			return nil
		}
		// 记下发过「已过期」提醒的到期日。等提醒的时候改过到期日的，按新的来，不记。
		for _, item := range due {
			if item.daysLeft(day) >= 0 {
				continue
			}
			for index := range current.Domains {
				if stored := &current.Domains[index]; stored.ID == item.ID && stored.Domain == item.Domain && stored.Expiry == item.Expiry {
					stored.ExpiredNotice = item.Expiry
				}
			}
		}
		return nil
	})
	if err != nil {
		client.Logger().Warn("domain.save_failed", "error", err.Error())
	}
}

func (s *service) prefix() string {
	if s.a == nil || s.a.Registry == nil {
		return "."
	}
	return s.a.Registry.Prefix()
}

// reminder 是当天的提醒。
func reminder(due, all []record, day, prefix string) string {
	return fmt.Sprintf("🔔 <b>域名续期提醒</b>\n\n%s 有 %d 个域名要处理：\n\n", day, len(due)) +
		render(sortForDisplay(due, all), day) +
		"\n\n续完发 " + command.Code(prefix+"domain renew 编号") + " 就不再提醒；过期的只提醒这一次。"
}

// deliver 把提醒发到 receiptTo（空着是收藏夹）。很长时分几条发，哪一条没发出去都算失败：
// 重试时前面几条会重复，总比漏掉只发一次的「已过期」提醒好。
func deliver(ctx context.Context, client *bot.Client, receiptTo, text string) error {
	peer, err := client.ResolveTarget(ctx, kit.OrDefault(receiptTo, "me"))
	if err != nil {
		return err
	}
	for _, page := range command.HTMLPages(text, command.PageLimit) {
		if _, err := client.SendHTML(ctx, peer, page, bot.SendOptions{}); err != nil {
			return err
		}
	}
	return nil
}
