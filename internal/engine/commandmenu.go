package engine

// BotCommand is one entry of the command menu.
type BotCommand struct {
	Command     string
	Description string
}

// commandMenu is the list a frontend can show as a menu (GET /v1/commands). Commands that change
// a lot at once (/consolidate, /reembed) or need an argument to be useful (/unpin) stay out of it so that a
// stray tap does nothing heavy; /help lists everything. Every entry must also appear in help (tested).
var commandMenu = []BotCommand{
	{Command: "help", Description: "查看所有命令"},
	{Command: "memory", Description: "查看记忆（后面加关键词可检索）"},
	{Command: "forget", Description: "删除一条记忆：/forget <id>"},
	{Command: "edit", Description: "修改一条记忆：/edit <id> <新内容>"},
	{Command: "profile", Description: "查看核心档案"},
	{Command: "learning", Description: "查看学习进度"},
	{Command: "pin", Description: "把我刚才的回复固定为说话风格示例"},
	{Command: "pins", Description: "查看风格示例"},
	{Command: "style", Description: "风格笔记、复盘与审批"},
	{Command: "status", Description: "后端、记忆与 token 用量"},
	{Command: "balance", Description: "DeepSeek 账户余额"},
	{Command: "plugins", Description: "查看插件工具"},
	{Command: "visiontest", Description: "检测读图模型是否真的能读图"},
	{Command: "model", Description: "查看或切换这个对话用的模型"},
	{Command: "voice", Description: "语音回复：on / auto / weighted / off"},
}
