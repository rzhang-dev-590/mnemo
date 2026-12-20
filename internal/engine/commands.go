// Chat commands (/memory, /profile, ...): plain text in, plain text out, so any frontend can use them.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"mnemo/internal/assets"
	"mnemo/internal/store"
)

const help = `可用命令：
/memory [关键词]  查看记忆（带关键词则按相关度检索）
/forget <id>  永久删除一条记忆
/edit <id> <新内容>  修改一条记忆
/profile  查看核心档案；/profile set <内容> 手动设置；/profile reload 从 profile.md 重新载入
/learning  查看学习进度
/pin  把我刚才的回复固定为“说话风格示例”（换模型后用来保持语气）
/pins  查看风格示例；/unpin <序号> 取消
/reembed  换了嵌入模型后，重新计算记忆向量
/consolidate  立即整理记忆（会先自动备份）
/reset  让对话从头开始（清空摘要与近期窗口，保留记忆/档案/风格示例）
/style  风格笔记与复盘：/style review 立即复盘；approve / reject 审批提案；rollback 回滚；bad <原因> 标记刚才那句说得不好
/status  查看后端、记忆与 token 用量（含缓存命中率）
/model  查看可用的对话模型；/model <名字> 只给这个对话切换模型（记忆整理等不变）
/balance  查询账户余额：装了带 api_balance 的插件时由插件查（/balance <服务名> 指定服务，如 deepseek），否则查当前对话模型端点的 DeepSeek 余额
/visiontest  检测读图模型是否真的能读图
/voice  语音回复：/voice on 总是语音；auto 仅当我发语音时；weighted 按概率随机；off 关闭（你说“发条语音”时一定发语音）
/plugins  查看插件工具；/plugins reload 重新发现
发送图片即可读图（公式、手写、截图）；发送语音消息会先转成文字再回答（需启用 STT）。`

// ---------------------------------------------------------------- commands

func (a *App) command(ctx context.Context, chat int64, text string) {
	a.runCommand(ctx, chat, text, func(s string) { a.send(ctx, chat, s) })
}

// runCommand runs one chat command; every piece of its output goes through reply, so a frontend other than Telegram
// (POST /v1/command) can collect it. The caller holds the conversation's lock.
func (a *App) runCommand(ctx context.Context, chat int64, text string, reply func(string)) {
	head, rest, _ := strings.Cut(text, " ")
	cmd, _, _ := strings.Cut(head, "@")
	cmd = strings.ToLower(cmd)
	rest = strings.TrimSpace(rest)
	switch cmd {
	case "/start", "/help":
		reply(help)
	case "/memory":
		var mems []store.Memory
		if rest != "" {
			var err error
			if mems, err = a.mm.Retrieve(ctx, rest, 15); err != nil {
				reply("检索失败：" + truncate(err.Error(), 200))
				return
			}
		} else {
			mems = a.st.ActiveMemories()
			sort.Slice(mems, func(i, j int) bool { return mems[i].ID > mems[j].ID })
			if len(mems) > 15 {
				mems = mems[:15]
			}
		}
		if len(mems) == 0 {
			reply("没有找到记忆。")
			return
		}
		var b strings.Builder
		for _, m := range mems {
			fmt.Fprintf(&b, "#%d [%s·%d] %s\n", m.ID, m.Kind, m.Importance, m.Text)
		}
		reply(strings.TrimSpace(b.String()))
	case "/forget":
		var id int64
		if _, err := fmt.Sscanf(rest, "%d", &id); err != nil {
			reply("用法：/forget <记忆id>")
			return
		}
		ok, err := a.st.DeleteMemory(id)
		switch {
		case err != nil:
			reply("删除失败：" + truncate(err.Error(), 200))
		case ok:
			reply(fmt.Sprintf("已永久删除记忆 #%d。（原始聊天日志不受影响，见 README。）", id))
		default:
			reply("没有这条记忆。")
		}
	case "/edit":
		idStr, newText, _ := strings.Cut(rest, " ")
		newText = strings.TrimSpace(newText)
		var id int64
		if _, err := fmt.Sscanf(idStr, "%d", &id); err != nil || newText == "" {
			reply("用法：/edit <记忆id> <新内容>")
			return
		}
		if _, ok := a.st.GetMemory(id); !ok {
			reply("没有这条记忆。")
			return
		}
		v, err := a.emb.Embed(ctx, []string{newText})
		if err != nil {
			reply("嵌入服务不可用：" + truncate(err.Error(), 200))
			return
		}
		if err := a.st.EditMemory(id, newText, a.emb.Model(), v[0]); err != nil {
			reply("更新失败：" + truncate(err.Error(), 200))
			return
		}
		reply(fmt.Sprintf("已更新记忆 #%d。", id))
	case "/profile":
		if strings.TrimSpace(rest) == "reload" {
			b, err := os.ReadFile(a.profilePath)
			if err != nil {
				reply("读取 profile.md 失败：" + truncate(err.Error(), 200))
				return
			}
			text := strings.TrimSpace(string(b))
			if text == "" || text == strings.TrimSpace(assets.ProfileExample) {
				reply("profile.md 还是空白模板，请先填好再 /profile reload。")
				return
			}
			if err := a.st.SetCore(text, "reload profile.md"); err != nil {
				reply("保存失败：" + truncate(err.Error(), 200))
				return
			}
			reply("核心档案已从 profile.md 重新载入。")
			return
		}
		if after, ok := strings.CutPrefix(rest, "set "); ok {
			if err := a.st.SetCore(strings.TrimSpace(after), "manual"); err != nil {
				reply("保存失败：" + truncate(err.Error(), 200))
				return
			}
			reply("核心档案已更新。")
			return
		}
		if c := a.st.Core(); c != "" {
			reply(c)
		} else {
			reply("（核心档案为空，可用 /profile set <内容> 设置）")
		}
	case "/learning":
		ls := a.st.ListLearning(20)
		if len(ls) == 0 {
			reply("还没有学习进度记录。")
			return
		}
		var b strings.Builder
		for _, l := range ls {
			fmt.Fprintf(&b, "%s [%s]", l.Topic, l.Status)
			if l.ErrorPattern != "" {
				b.WriteString(" — " + l.ErrorPattern)
			}
			b.WriteByte('\n')
		}
		reply(strings.TrimSpace(b.String()))
	case "/pin":
		last, ok := a.st.LastByRole(chat, "assistant", 0)
		if !ok {
			reply("还没有可以固定的回复。")
			return
		}
		if err := a.st.AddPin(truncate(last.Content, 600), a.cfg.MaxPins); err != nil {
			reply("保存失败：" + truncate(err.Error(), 200))
			return
		}
		reply(fmt.Sprintf("已固定为风格示例（最多保留 %d 条，超出会挤掉最早的）。", a.cfg.MaxPins))
	case "/pins":
		pins := a.st.Pins()
		if len(pins) == 0 {
			reply("还没有风格示例。回复你喜欢的语气后用 /pin 固定。")
			return
		}
		var b strings.Builder
		for i, p := range pins {
			fmt.Fprintf(&b, "%d. %s\n", i+1, truncate(p, 120))
		}
		reply(strings.TrimSpace(b.String()))
	case "/unpin":
		var n int
		if _, err := fmt.Sscanf(rest, "%d", &n); err != nil || !a.st.RemovePin(n) {
			reply("用法：/unpin <序号>（序号见 /pins）")
			return
		}
		reply("已取消。")
	case "/reembed":
		n := a.mm.NeedReembed()
		if n == 0 {
			reply("所有记忆的向量都已匹配当前嵌入模型。")
			return
		}
		reply(fmt.Sprintf("重新计算 %d 条记忆的向量…", n))
		a.maintMu.Lock()
		done, err := a.mm.Reembed(ctx)
		a.maintMu.Unlock()
		if err != nil {
			reply(fmt.Sprintf("已完成 %d 条，出错：%s", done, truncate(err.Error(), 200)))
			return
		}
		reply(fmt.Sprintf("完成：%d 条。", done))
	case "/reset":
		if rest != "确认" && rest != "ok" {
			reply("/reset 会让对话从头开始：清空滚动摘要和最近对话窗口，旧对话也不再被提取成记忆。\n" +
				"不会动：已有记忆、核心档案、风格示例，历史消息仍保存在磁盘上。\n" +
				"确定的话发：/reset 确认")
			return
		}
		a.maintMu.Lock()
		n, err := a.st.ResetChat(chat)
		a.maintMu.Unlock()
		if err != nil {
			reply("重置失败：" + truncate(err.Error(), 200))
			return
		}
		reply(fmt.Sprintf("好了，对话已重新开始（清掉了 %d 条未归档的近期消息和摘要）。记忆、核心档案和风格示例都还在。", n))
	case "/style":
		a.styleCommand(ctx, chat, rest, reply)
	case "/consolidate":
		reply("开始整理记忆（已先备份）…")
		stats, err := a.runMaintenance(ctx, chat, true)
		if err != nil {
			reply("整理没有完成：" + truncate(err.Error(), 200))
			return
		}
		reply(fmt.Sprintf("完成：归档 %d，合并 %d，核心档案%s。", stats.Archived, stats.Merged,
			map[bool]string{true: "已更新", false: "未变化"}[stats.CoreUpdated]))
	case "/status":
		c := a.st.CountMemories()
		last := "从未"
		if f := a.st.MetaFloat("last_consolidation"); f > 0 {
			last = time.Unix(int64(f), 0).In(a.cfg.Loc).Format("01-02 15:04")
		}
		vision := "关"
		if a.vision != nil {
			vision = "开"
		}
		out := fmt.Sprintf("对话模型：%s\n整理模型：%s\n复盘模型：%s\n读图：%s\n联网搜索：%s\n嵌入模型：%s\n记忆：有效 %d / 已取代 %d / 归档 %d（待重新嵌入 %d）\n风格示例：%d 条\n上次整理：%s",
			a.cfg.LLM.Model, a.cfg.Maint.Model, a.cfg.Review.Model, vision, map[bool]string{true: "开", false: "关"}[a.cfg.SearchEnabled],
			a.emb.Model(), c["active"], c["superseded"], c["archived"],
			a.mm.NeedReembed(), len(a.st.Pins()), last)
		if v := a.style.Active(); v.N > 0 {
			out += fmt.Sprintf("\n风格笔记：v%d（%d 字）", v.N, len([]rune(v.Text)))
		}
		for _, k := range [][2]string{{"chat", "对话"}, {"maint", "后台整理"}, {"vision", "读图"}, {"review", "风格复盘"}} {
			if l := a.describeUsage(k[0], k[1]); l != "" {
				out += "\n累计 " + l
			}
		}
		reply(out)
	case "/plugins":
		if strings.EqualFold(rest, "reload") {
			reply("重新发现中…")
			reply(a.discoverAll(ctx))
			return
		}
		reply(a.pluginStatus())
	case "/model":
		a.modelCommand(chat, rest, reply)
	case "/voice":
		if a.tts == nil {
			reply("当前没有启用语音回复（设置 TTS_ENABLED=true 以及 TTS_BASE_URL / TTS_MODEL）")
			return
		}
		switch strings.ToLower(rest) {
		case "on", "always":
			a.ttsMode.Store(ttsAlways)
		case "auto":
			a.ttsMode.Store(ttsAuto)
		case "weighted", "mix":
			a.ttsMode.Store(ttsWeighted)
		case "off":
			a.ttsMode.Store(ttsOff)
		case "":
		default:
			reply("用法：/voice on | auto | weighted | off（直接说“发条语音”“别发语音”优先于这个设置）")
			return
		}
		reply(map[int32]string{ttsOff: "语音回复：关闭", ttsAuto: "语音回复：auto（你发语音时我才用语音回）", ttsAlways: "语音回复：总是",
			ttsWeighted: fmt.Sprintf("语音回复：按权重（你发语音时 %.0f%%，发文字时 %.0f%%）", a.cfg.TTSWeightVoice*100, a.cfg.TTSWeightText*100)}[a.ttsMode.Load()] + "（重启后恢复为 TTS_MODE）")
	case "/visiontest":
		if a.vision == nil {
			reply(errVisionOff.Error())
			return
		}
		if err := a.probeVision(ctx); err != nil {
			reply("读图自检未通过：" + truncate(err.Error(), 300))
			return
		}
		reply("读图自检通过：模型能读出测试图里的数字。")
	case "/balance":
		// A plugin that offers api_balance owns the lookup (its own URL, key, currency, custom services); the model endpoint's
		// own /user/balance is the fallback when there is no such plugin.
		a.ensurePlugins(ctx)
		if a.plug.has("api_balance") {
			var c toolCall
			c.ID, c.Function.Name, c.Function.Arguments = "balance", "api_balance", "{}"
			if rest != "" {
				b, _ := json.Marshal(map[string]string{"service": rest})
				c.Function.Arguments = string(b)
			}
			out := a.callPlugin(ctx, c, &turnState{chat: chat})
			if strings.HasPrefix(out, "插件调用失败") {
				reply(out)
			} else {
				reply("余额：" + out)
			}
			return
		}
		b, ok := a.backendFor(chat, "").Chat.(interface {
			Balance(context.Context) (string, error)
		})
		if !ok {
			reply("当前后端不支持查询余额。")
			return
		}
		text, err := b.Balance(ctx)
		if err != nil {
			reply("查询失败：" + truncate(err.Error(), 200))
			return
		}
		reply("余额：" + text)
	default:
		reply("未知命令。发送 /help 查看可用命令。")
	}
}
