package domain

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MiCat-S/mibot-lite/internal/bot"
	"github.com/MiCat-S/mibot-lite/internal/command"
	"github.com/MiCat-S/mibot-lite/internal/commands/kit"
)

// parseEarly 认提前天数：1 到 365 的整数。
func parseEarly(text string) (int, bool) {
	if !kit.IsDigits(text) {
		return 0, false
	}
	value, err := strconv.Atoi(text)
	return value, err == nil && value >= 1 && value <= maxEarly
}

// accountWords 后面跟的是账号；不带 @ 的账号（比如「账号1」）要这样写。
var accountWords = []string{"account", "acc", "账号"}

// add 处理 add 域名 [官网] 到期日 [提前天数] [账号]，参数顺序随意，按长相认。
func (s *service) add(ctx context.Context, inv *command.Invocation) error {
	usage := "domain add 域名 [官网] 到期日 [提前天数] [账号]"
	if inv.Arg(1) == "" {
		return kit.Usage(inv.Prefix, usage)
	}
	domain, ok := cleanDomain(inv.Arg(1))
	if !ok {
		return kit.Failf("域名格式不对：%s，例如 xxx.pp.ua", inv.Arg(1))
	}
	item := record{Domain: domain, Early: defaultEarly}
	var officialGiven, accountGiven, earlyGiven bool
	rest := inv.Args[2:]
	for index := 0; index < len(rest); index++ {
		token := rest[index]
		lower := strings.ToLower(token)
		switch {
		case lower == "exp" || lower == "expiry" || lower == "到期":
		case slices.Contains(accountWords, lower) && index+1 < len(rest):
			index++
			item.Account, accountGiven = rest[index], true
		case strings.Contains(token, "@"):
			item.Account, accountGiven = token, true
		case isURL(token):
			item.Official, officialGiven = cleanOfficial(token), true
		default:
			if date, ok := parseDate(token); ok {
				item.Expiry = date
				continue
			}
			if early, ok := parseEarly(token); ok {
				item.Early, earlyGiven = early, true
				continue
			}
			return kit.Failf("看不懂这个参数：%s，用法：%s%s", token, inv.Prefix, usage)
		}
	}
	if item.Expiry == "" {
		return kit.Failf("没写到期日，日期可以写 %s", dateFormats)
	}
	var saved record
	var created bool
	err := s.store.Update(func(doc *document) error {
		saved, created = doc.upsert(item, officialGiven, accountGiven, earlyGiven)
		return nil
	})
	if err != nil {
		return err
	}
	verb := "已更新"
	if created {
		verb = "已添加"
	}
	return inv.Edit(ctx, "✅ "+verb+" "+command.Code(saved.Domain)+"\n\n"+render([]record{saved}, today(time.Now())))
}

// importList 批量加。第一行是 import [官网] [提前天数] [账号]，下面每行一个域名；
// 下面没写就读被回复的那条消息。
func (s *service) importList(ctx context.Context, inv *command.Invocation) error {
	header, body, _ := strings.Cut(inv.RawAfter(1), "\n")
	if strings.TrimSpace(body) == "" {
		reply, err := kit.Reply(ctx, inv)
		if err != nil {
			return err
		}
		if reply != nil {
			body = reply.Content()
		}
	}
	if strings.TrimSpace(body) == "" {
		return kit.Fail("列表写在命令下面一起发，或者回复一条列表消息；每行 域名 到期日 或 域名 剩 N 天")
	}
	defaults := importDefaults{early: defaultEarly}
	fields := strings.Fields(header)
	for index := 0; index < len(fields); index++ {
		token, lower := fields[index], strings.ToLower(fields[index])
		switch {
		case isURL(token):
			defaults.official = cleanOfficial(token)
		case slices.Contains(accountWords, lower) && index+1 < len(fields):
			index++
			defaults.account = fields[index]
		case strings.Contains(token, "@"):
			defaults.account = token
		default:
			if early, ok := parseEarly(token); ok {
				defaults.early, defaults.earlyGiven = early, true
				continue
			}
			return kit.Failf("看不懂这个参数：%s，用法：%sdomain import [官网] [提前天数] [账号]", token, inv.Prefix)
		}
	}
	entries, skipped := parseImport(body, defaults, today(time.Now()))
	var added, updated int
	err := s.store.Update(func(doc *document) error {
		added, updated = 0, 0
		for _, entry := range entries {
			if _, created := doc.upsert(entry.record, entry.officialGiven, entry.accountGiven, entry.earlyGiven); created {
				added++
			} else {
				updated++
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return kit.Fail("一个都没加上：每行要有域名和到期日（或「剩 N 天」），比如 xxx.pp.ua 2027-04-01")
	}
	text := fmt.Sprintf("✅ 已添加 %d 个，更新 %d 个", added, updated)
	if len(skipped) > 0 {
		quoted := make([]string, len(skipped))
		for index, line := range skipped {
			quoted[index] = command.Code(kit.TruncateRunes(line, 60))
		}
		text = fmt.Sprintf("⚠️ 已添加 %d 个，更新 %d 个；%d 行没认出到期日，跳过了：\n", added, updated, len(skipped)) + strings.Join(quoted, "\n")
	}
	return inv.Edit(ctx, text)
}

// importDefaults 是 import 那一行写的默认值，每行自己写了就用自己的。
type importDefaults struct {
	official, account string
	early             int
	earlyGiven        bool
}

type importEntry struct {
	record
	officialGiven, accountGiven, earlyGiven bool
}

// parseImport 解析批量导入的列表。每行认一个域名、一个到期日（或「剩 N 天」），
// 还可以带官网、邮箱账号和行尾的提前天数；只有邮箱、没有到期日的行是账号头，
// 后面几行都归这个账号。没有到期日的行跳过，同一个域名只认第一次。
func parseImport(body string, defaults importDefaults, day string) ([]importEntry, []string) {
	var entries []importEntry
	var skipped []string
	seen := map[string]bool{}
	account := defaults.account
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		email := emailInLine.FindString(line)
		date := dateInLine.FindString(line)
		left := daysLeftInLine.FindStringSubmatch(line)
		if email != "" && date == "" && left == nil {
			account = strings.TrimRight(email, ":：,，;；")
			continue
		}
		domain := lineDomain(line)
		if domain == "" {
			continue
		}
		if seen[domain] {
			continue
		}
		entry := importEntry{record: record{Domain: domain, Official: defaults.official, Account: account, Early: defaults.early},
			officialGiven: defaults.official != "", accountGiven: account != "", earlyGiven: defaults.earlyGiven}
		if parsed, ok := parseDate(date); ok {
			entry.Expiry = parsed
		} else if left != nil {
			days, _ := strconv.Atoi(left[1])
			entry.Expiry = addDays(day, days)
		} else {
			skipped = append(skipped, line)
			continue
		}
		if url := urlInLine.FindString(line); url != "" {
			entry.Official, entry.officialGiven = cleanOfficial(url), true
		}
		if email != "" {
			entry.Account, entry.accountGiven = strings.TrimRight(email, ":：,，;；"), true
		}
		// 行尾单独一个数字是提前天数；「剩 N 天」里的 N 不算。
		if fields := strings.Fields(line); left == nil && len(fields) > 2 {
			if early, ok := parseEarly(fields[len(fields)-1]); ok {
				entry.Early, entry.earlyGiven = early, true
			}
		}
		seen[domain] = true
		entries = append(entries, entry)
	}
	return entries, skipped
}

// lineDomain 找一行里的域名：跳过网址、邮箱、日期和行首的序号（1. 或 1、）。
func lineDomain(line string) string {
	for _, token := range strings.Fields(line) {
		if isURL(token) || strings.Contains(token, "@") {
			continue
		}
		if _, ok := parseDate(token); ok {
			continue
		}
		candidate := domainInLine.FindString(token)
		if candidate == "" || !strings.ContainsFunc(candidate, func(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' }) {
			continue
		}
		if domain, ok := cleanDomain(candidate); ok {
			return domain
		}
	}
	return ""
}

// editFields 是 edit 能改的字段，左边是用户写的，右边是统一的名字。
var editFields = map[string]string{
	"expiry": "expiry", "exp": "expiry", "到期": "expiry",
	"date": "date", "注册": "date",
	"early": "early", "提前": "early",
	"official": "official", "官网": "official",
	"account": "account", "账号": "account",
}

// resolveTargets 把编号或域名换成记录的下标；有找不到的就报出来。编号之间可以用空格或逗号隔开。
func resolveTargets(doc *document, targets []string, prefix string) ([]int, error) {
	var found []int
	var missing []string
	for _, target := range targets {
		for _, part := range strings.Split(target, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			index, ok := doc.find(part)
			switch {
			case !ok:
				missing = append(missing, part)
			case !slices.Contains(found, index):
				found = append(found, index)
			}
		}
	}
	if len(missing) > 0 {
		return nil, kit.Failf("找不到 %s，%sdomain 看全部编号", strings.Join(missing, "、"), prefix)
	}
	if len(found) == 0 {
		return nil, kit.Fail("要写编号或域名")
	}
	return found, nil
}

// edit 处理 edit 编号|域名… 字段 新值；只写一个目标不写字段时显示那一条。
func (s *service) edit(ctx context.Context, inv *command.Invocation) error {
	usage := "domain edit 编号|域名… expiry|date|early|official|account 新值"
	tokens := inv.Args[1:]
	fieldAt := slices.IndexFunc(tokens, func(token string) bool { return editFields[strings.ToLower(token)] != "" })
	if fieldAt < 0 {
		if len(tokens) != 1 {
			return kit.Usage(inv.Prefix, usage)
		}
		doc, err := s.store.Read()
		if err != nil {
			return err
		}
		index, ok := doc.find(tokens[0])
		if !ok {
			return kit.Failf("找不到 %s，%sdomain 看全部编号", tokens[0], inv.Prefix)
		}
		return inv.Edit(ctx, render([]record{doc.Domains[index]}, today(time.Now())))
	}
	field := editFields[strings.ToLower(tokens[fieldAt])]
	value := strings.Join(tokens[fieldAt+1:], " ")
	if fieldAt == 0 || value == "" {
		return kit.Usage(inv.Prefix, usage)
	}
	apply, err := editor(field, value)
	if err != nil {
		return err
	}
	var changed []record
	err = s.store.Update(func(doc *document) error {
		indexes, err := resolveTargets(doc, tokens[:fieldAt], inv.Prefix)
		if err != nil {
			return err
		}
		changed = changed[:0]
		for _, index := range indexes {
			apply(&doc.Domains[index])
			changed = append(changed, doc.Domains[index])
		}
		return nil
	})
	if err != nil {
		return err
	}
	return inv.Edit(ctx, fmt.Sprintf("✅ 已修改 %d 个\n\n", len(changed))+render(changed, today(time.Now())))
}

// editor 检查新值，返回改记录的函数。
func editor(field, value string) (func(*record), error) {
	switch field {
	case "expiry":
		date, ok := parseDate(value)
		if !ok {
			return nil, kit.Failf("日期不对：%s，可以写 %s", value, dateFormats)
		}
		return func(item *record) { item.Expiry = date }, nil
	case "date":
		date, ok := parseDate(value)
		if !ok {
			return nil, kit.Failf("日期不对：%s，可以写 %s", value, dateFormats)
		}
		// 注册日不单独存：改注册日就是把到期日改成它的一年后。
		return func(item *record) { item.Expiry = addDays(date, validityDays) }, nil
	case "early":
		early, ok := parseEarly(value)
		if !ok {
			return nil, kit.Fail("提前天数要写 1 到 365 的整数")
		}
		return func(item *record) { item.Early = early }, nil
	case "official":
		if value == "-" {
			return func(item *record) { item.Official = "" }, nil
		}
		if !isURL(value) {
			return nil, kit.Fail("官网要写 http:// 或 https:// 开头的地址，写 - 是清空")
		}
		official := cleanOfficial(value)
		return func(item *record) { item.Official = official }, nil
	default:
		if value == "-" {
			value = ""
		}
		return func(item *record) { item.Account = value }, nil
	}
}

// renew 处理 renew 编号|域名… [新到期日]：续完了记一下，不写日期在原到期日上延一年。
func (s *service) renew(ctx context.Context, inv *command.Invocation) error {
	tokens := inv.Args[1:]
	date := ""
	if len(tokens) > 1 {
		if parsed, ok := parseDate(tokens[len(tokens)-1]); ok {
			date, tokens = parsed, tokens[:len(tokens)-1]
		}
	}
	if len(tokens) == 0 {
		return kit.Usage(inv.Prefix, "domain renew 编号|域名… [新到期日]")
	}
	var changed []record
	err := s.store.Update(func(doc *document) error {
		indexes, err := resolveTargets(doc, tokens, inv.Prefix)
		if err != nil {
			return err
		}
		changed = changed[:0]
		for _, index := range indexes {
			item := &doc.Domains[index]
			if date != "" {
				item.Expiry = date
			} else {
				item.Expiry = addYear(item.Expiry)
			}
			changed = append(changed, *item)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return inv.Edit(ctx, fmt.Sprintf("✅ 已续期 %d 个\n\n", len(changed))+render(changed, today(time.Now())))
}

// remove 处理 rm 编号|域名…|all。
func (s *service) remove(ctx context.Context, inv *command.Invocation) error {
	tokens := inv.Args[1:]
	if len(tokens) == 0 {
		return kit.Usage(inv.Prefix, "domain rm 编号|域名…|all")
	}
	var removed []string
	err := s.store.Update(func(doc *document) error {
		removed = removed[:0]
		if len(tokens) == 1 && strings.EqualFold(tokens[0], "all") {
			for _, item := range doc.Domains {
				removed = append(removed, item.Domain)
			}
			doc.Domains = []record{}
			return nil
		}
		indexes, err := resolveTargets(doc, tokens, inv.Prefix)
		if err != nil {
			return err
		}
		sort.Sort(sort.Reverse(sort.IntSlice(indexes)))
		for _, index := range indexes {
			removed = append(removed, doc.Domains[index].Domain)
			doc.Domains = slices.Delete(doc.Domains, index, index+1)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(removed) == 0 {
		return inv.EditText(ctx, "✅ 本来就没有记录")
	}
	return inv.EditText(ctx, fmt.Sprintf("✅ 已删除 %d 个：%s", len(removed), strings.Join(removed, "、")))
}

// mapSuffix 处理 map [后缀 官网]：记下某个后缀的官网，以后加的域名按它填。已有的记录不动，
// 和原插件一样：官网空着可能是特意清掉的。
func (s *service) mapSuffix(ctx context.Context, inv *command.Invocation) error {
	if inv.Arg(1) == "" {
		doc, err := s.store.Read()
		if err != nil {
			return err
		}
		lines := []string{"🔔 <b>后缀和官网</b>", "", "<b>自己加的</b>"}
		suffixes := make([]string, 0, len(doc.OfficialMap))
		for suffix := range doc.OfficialMap {
			suffixes = append(suffixes, suffix)
		}
		sort.Strings(suffixes)
		for _, suffix := range suffixes {
			lines = append(lines, command.Code(suffix)+" → "+command.Escape(doc.OfficialMap[suffix]))
		}
		if len(suffixes) == 0 {
			lines = append(lines, "无")
		}
		lines = append(lines, "", "<b>内置</b>")
		for _, entry := range builtinOfficial {
			lines = append(lines, command.Escape(strings.Join(entry.suffixes, " "))+" → "+command.Escape(entry.official))
		}
		return inv.Edit(ctx, strings.Join(lines, "\n"))
	}
	suffix, ok := cleanSuffix(inv.Arg(1))
	if !ok || !isURL(inv.Arg(2)) {
		return kit.Usage(inv.Prefix, "domain map 后缀 官网")
	}
	official := cleanOfficial(inv.Arg(2))
	err := s.store.Update(func(doc *document) error {
		if doc.OfficialMap == nil {
			doc.OfficialMap = map[string]string{}
		}
		doc.OfficialMap[suffix] = official
		return nil
	})
	if err != nil {
		return err
	}
	return inv.EditText(ctx, "✅ 已记下："+suffix+" 的官网是 "+official+"，以后加这个后缀的域名自动填上")
}

func (s *service) unmapSuffix(ctx context.Context, inv *command.Invocation) error {
	suffix, ok := cleanSuffix(inv.Arg(1))
	if !ok {
		return kit.Usage(inv.Prefix, "domain unmap 后缀")
	}
	found := false
	err := s.store.Update(func(doc *document) error {
		_, found = doc.OfficialMap[suffix]
		delete(doc.OfficialMap, suffix)
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return kit.Failf("没有记过 %s，%sdomain map 看全部", suffix, inv.Prefix)
	}
	return inv.EditText(ctx, "✅ 已删除 "+suffix+" 的官网")
}

// notify 处理 notify [对话|off]：提醒发到哪里。
func (s *service) notify(ctx context.Context, inv *command.Invocation) error {
	value := inv.Arg(1)
	if value == "" {
		doc, err := s.store.Read()
		if err != nil {
			return err
		}
		return inv.EditText(ctx, "提醒发到："+receiptLabel(doc.ReceiptTo))
	}
	switch strings.ToLower(value) {
	case "off":
		value = "off"
	case "me", "self":
		value = ""
	default:
		// 记成解析出来的 ID：用户名会换主人，提醒里有账号邮箱，不能发错人。
		peer, err := inv.Client.ResolveTarget(ctx, value)
		if err != nil {
			return kit.FailWith("找不到这个对话", err)
		}
		value = bot.InputPeerID(peer) // 自己（收藏夹）解析出来是空，正好就是默认值
	}
	if err := s.store.Update(func(doc *document) error { doc.ReceiptTo = value; return nil }); err != nil {
		return err
	}
	if value == "off" {
		return inv.EditText(ctx, "✅ 已关闭提醒，域名照样记着，"+inv.Prefix+"domain 随时能看")
	}
	return inv.EditText(ctx, "✅ 提醒已改为发到"+receiptLabel(value))
}

func receiptLabel(receiptTo string) string {
	switch receiptTo {
	case "":
		return "收藏夹"
	case "off":
		return "关闭"
	}
	return receiptTo
}
