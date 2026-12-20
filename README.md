# mnemo

[中文](#%E4%B8%AD%E6%96%87) | [English](#english)

---

## 中文

自托管的对话引擎（agent harness），目标是在有限的上下文下让大模型的人设保持连续：用本地检索式长期记忆和风格锚点代替整段历史回放。Go 编写，**零第三方依赖**，单个静态二进制，换模型后记忆可延续，同时提供 OpenAI 兼容 API。
后端可以是任意 OpenAI 兼容接口（DeepSeek API、本地 llama.cpp / vLLM 的 Qwen 等）；记忆全部存在本地，按检索注入，而不是每轮回放全部历史。

### 特性
- **通用后端**：`LLM_BASE_URL + LLM_API_KEY + LLM_MODEL`；对话、后台记忆整理、读图、嵌入可分别配置。
- **长期记忆（检索式）**：每轮只注入 top-K 相关记忆 + 核心档案 + 滚动摘要 + 最近若干条原文。
- **记忆自我优化**：每 N 轮抽取（仅用户亲口所述）→ 新旧去重/更新（旧条目标记为“已取代”，不删除）→ 空闲时滚动摘要与整理（归档陈旧低重要度、合并重复、重写核心档案，整理前自动备份）。
- **学习进度表**：记录知识点状态与反复出现的错误模式，后续对话中会引用。
- **换模型可延续**（见下）。
- **读图**：发图片即可（需要视觉模型）。启动时会用随机数字图自检读图模型，防止不支持图片的模型编造转写。
- 数据全在 `/data`（JSONL + 快照），无数据库服务。

### 快速开始（Docker）
```bash
cp .env.example .env     # 只需填 API_KEY、LLM_*、EMBED_*（其余可选；Docker 下 API_ADDR 已自动设置）
docker compose up -d --build
docker compose logs -f mnemo
```
启动后打开 `http://127.0.0.1:8088/` 就是内置网页。要用 Telegram，见文末「Telegram 前端」（独立程序）。

### 不用 Docker 直接运行
程序是单个静态二进制，不依赖 Docker：
```bash
make build                                   # 需要 Go ≥ 1.22，产物 bin/mnemo
cp .env.example .env                         # 填 API_ADDR、API_KEY、LLM_*、EMBED_* 等
set -a; source .env; set +a                  # 程序不会自己读 .env，要先导入环境变量
export DATA_DIR=$PWD/data CONFIG_DIR=$PWD/config
mkdir -p "$DATA_DIR" "$CONFIG_DIR"
./bin/mnemo defaults persona > config/persona.md   # 可选：取出人设示例，随时编辑
./bin/mnemo run
```
- `DATA_DIR` 默认是 `/data`（容器内路径），裸机运行必须改到可写目录；同一个数据目录同一时间只能有一个进程，别和 Docker 版同时跑。
- 用 shell `source` 加载 `.env` 时，含引号的 JSON 值要加单引号：`LLM_EXTRA_BODY='{"thinking":{"type":"disabled"}}'`。Docker Compose 不会去掉引号，两种方式共用一个 `.env` 会冲突，建议分开两个文件。
- `Ctrl+C` 会正常退出。后台常驻可以用 `nohup ./bin/mnemo run > mnemo.log 2>&1 &`，或写成 systemd 服务：
```ini
[Unit]
Description=mnemo
After=network-online.target

[Service]
WorkingDirectory=/opt/mnemo
EnvironmentFile=/opt/mnemo/.env
Environment=DATA_DIR=/opt/mnemo/data CONFIG_DIR=/opt/mnemo/config
ExecStart=/opt/mnemo/mnemo run
Restart=on-failure

[Install]
WantedBy=multi-user.target
```
（systemd 单元只是参考写法，未实测。）

### HTTP API：把它当“本地模型”接任意前端
设 `API_ADDR=:8088` 和 `API_KEY=<随机长串>` 后，服务提供 OpenAI 兼容接口和下面的客户端 API（`API_ADDR`/`API_KEY` 是必填：所有前端都通过它接入）：

| 接口 | 说明 |
|---|---|
| `POST /v1/chat/completions` | 模型 `mnemo`：带记忆/人设；**只取最后一条 user 消息**，前端发来的历史和 system 一律忽略（历史、记忆由服务端管理）。支持 `stream`。 |
| 同上，模型 `mnemo-raw` | 纯透传到对话后端，不带记忆、不存储。把前端的“标题/标签生成”等辅助任务指向它，避免污染记忆。 |
| `GET /v1/models` | 列出以上两个模型 |
| `GET /v1/memory?q=` · `DELETE /v1/memory/{id}` | 查看/检索、删除记忆（前端可做记忆面板） |
| `GET /healthz` | 无需鉴权 |

- 前端里填：Base URL `http://<host>:8088/v1`，Key = `API_KEY`，模型 `mnemo`。
- 默认会话由 `DEFAULT_CHAT` 指定（不设则取 `ALLOWED_USER_IDS` 里最小的 ID，再不然是 1）；把它设成你的 Telegram 用户 ID，**网页端和 Telegram 就共享同一份记忆与历史**；用请求头 `X-Mnemo-Chat: <名字>`（或 `user` 字段）可开独立会话。
- 图片：支持 `image_url` 的 base64 `data:` URL；**不会代为抓取远程 URL**。
- 流式是“生成完整回复后分块回放”（保证记忆写入一致），首字延迟等于整条回复的生成时间。
- 默认只绑定本机回环（compose 里 `API_BIND`）；对外暴露请放在反向代理/VPN 后并启用 TLS。

#### 工具调用（前端抓图等）
`mnemo` 模型支持 OpenAI `tools`：前端在请求里声明自己的工具（如 `capture_screen`、`fetch_image`），模型需要时返回 `finish_reason: "tool_calls"`；前端执行后，把 `assistant(tool_calls)` 和 `tool` 结果消息接在同一条用户消息后面再发一次，服务端继续这一轮。
- 工具结果里的图片：放进 `tool` 消息的 `content`（`image_url` 的 base64 `data:` URL 数组，或直接给 `data:image/...` 字符串），服务端用读图模型转写成文字再交给对话模型。
- 这一轮的工具往返**不写入长期历史**，只存用户原话和最终回复。
- 每轮工具调用上限 `MAX_TOOL_ROUNDS`（默认 4）。最后 `TOOL_GRACE_ROUNDS`（默认 3，最多取上限的一半）轮开始时会告诉模型“还剩几次”，让它合并步骤、留出收尾；到限后不再提供工具，模型只能汇报已完成的、当前状态和下一步，这条汇报会像普通回复一样存下来，你回复“继续”就从它接着做（工具结果本身不会带到下一轮）。
- 对话模型需支持函数调用；DeepSeek 开启思考时，带 tools 的请求必须回传 `reasoning_content`（服务端会原样转发/返回，前端需照做）。**建议聊天保持关闭思考。**
- 限制：若同一次回复里混合了服务端内置工具和前端工具，会整体交给前端，模型之前的内置工具结果不会出现在下一次请求里。

#### 联网搜索（可选）
`SEARCH_ENABLED=true` 后，模型自带 `web_search` / `web_fetch` 两个工具，由服务端调用 DeepSeek 的 Search/Fetch API（约 5 元/千次成功请求，失败不计费）。Telegram 和 API 都可用。搜索词和 URL 会发送给该服务。

也可以改用自建的 [SearXNG](https://docs.searxng.org/)，不收费、不依赖第三方 API：`SEARCH_PROVIDER=searxng`，`SEARXNG_URL=http://searxng:8080`。SearXNG 的 `settings.yml` 需要启用 json 输出（否则返回 403）：

```yaml
use_default_settings: true
search:
  formats: [html, json]
server:
  secret_key: "换成随机字符串"
  limiter: false   # 仅内网使用时
```

此模式下 `web_fetch` 由程序内置抓取：只接受 http(s)，拒绝回环/内网/链路本地/CGNAT 地址（含重定向，防 SSRF），2 MiB 上限、20 秒超时，仅取 HTML/文本并转为纯文字。局限：不执行 JavaScript，非 UTF-8 编码（如 GBK）页面会乱码；SearXNG 只是聚合器，搜索词仍会发给它所用的公共搜索引擎。确需抓取内网地址时设 `FETCH_ALLOW_PRIVATE=true`。

#### 客户端 API：消息、事件流、文件

任何前端（网页、脚本、独立的 Telegram 客户端）都可以不用等整段回复，而是发消息后订阅事件。会话用 `?chat=<key>`、`X-Mnemo-Chat` 头或 body 里的 `chat` 区分；不填则是默认会话（与 Telegram 共享）。

- `POST /v1/messages` `{"text":"…","chat":"<key>"?}`：立即返回 202，回合在服务器上跑。
- `GET /v1/stream`：SSE 事件流（`user`、`delta`、`reset`、`tool_call`、`tool_result`、`file`、`text`、`notice`、`error`）。每个事件带会话内递增的 `id`，断线重连发 `Last-Event-ID` 即可补上错过的。Telegram 和定时任务的回合也会出现在同一条流上。`delta` 是正在写的回复的实时预览，`reset` 表示丢弃已显示的预览，`text` 才是最终回复，以它为准。
- `POST /v1/files`（multipart，`file` 字段，可带 `text`）：上传文件；图片走读图模型，其他文件交给声明了文件处理的插件。`GET /v1/files/{id}`：下载工具生成的文件（内存保存，最多 64 个、200 MB、24 小时）。
- `GET /v1/history?chat=…&before=<消息id>&limit=50`：按页取已存的对话（最新一页在前，页内从旧到新；折叠进摘要的消息也在，日志不裁剪），返回 `has_more`。
- `GET /v1/context?chat=…&query=…`：只读，显示下一轮会发给模型的内容：系统提示按小节、近期窗口、最后一条消息的上下文块、可用工具，各带估算的 token 数（`query` 默认是用户最后一句，用来检索记忆）。网页的「上下文」按钮用的就是它。
- `GET /v1/usage`：只读，各类调用（chat/maint/vision/review）的累计 token 数；配置了 `PRICE_*` 时附带约合花费和币种。插件的用量报告用它，不必读数据目录。
- `POST /v1/command` `{"text":"/status","chat":"…"?}`：运行聊天命令（与 Telegram 相同：`/memory`、`/status`、`/reset` 等），以文本返回输出。
- 语音：向 `POST /v1/files` 上传音频文件（`audio/*` 或 .ogg/.mp3/.m4a/.wav 等），服务器用 `STT_*` 转写后当作用户说的话，响应里的 `heard` 是转写结果。回复被朗读时，流里会先出现 `file` 事件（`voice:true`，用 `GET /v1/files/{id}` 取音频），随后的 `text` 事件带 `spoken:true`；`TTS_TEXT=false` 时还有 `voice_only:true`，表示文字只是语音的转写。朗读与否由 `/voice` 的模式和用户的要求决定，与 Telegram 相同。
- `GET /v1/backends?chat=…`、`PUT /v1/backends?chat=…` `{"name":"…"}`：列出可用的对话模型、为这个会话选择模型（见「多个模型」）。
- `GET /v1/commands`：聊天命令列表（`[{command, description}]`），客户端可据此做菜单；用 `POST /v1/command` 运行。
- `GET /v1/tasks?chat=…&closed=1`、`POST /v1/tasks` `{"title","goal"?,"steps"?,"report_every_minutes"?}`、`PATCH /v1/tasks/{id}` `{"status"?,"note"?,"add_steps"?,"done_steps"?,"report_every_minutes"?}`：查看、创建、修改这个会话的任务。规则与模型的 `task_*` 工具相同，被拒绝的修改返回 422 和原因。网页右上角的「任务」按钮就是它的界面。
- `POST /v1/trigger`：`chat` 填数字（会话号，如 Telegram 用户 ID）或字符串 key（或用头/查询参数）；不填则用默认会话。结果和文件走上面的事件流与下载，所有跟随该会话的前端（包括 Telegram）都会收到。
- `/v1/chat/completions` 返回真实的 `usage`（含缓存命中/未命中与推理 token）。
- 工具调用的完整记录（参数、结果、每轮如何结束）写在数据目录的 `toolcalls.jsonl`，提示词里只留简短的“执行记录”。

#### 内置网页

开启 API 后直接用浏览器打开 `http://<API_ADDR>/`，输入 `API_KEY` 即可聊天：历史、实时流式回复、工具调用过程、文件上传与下载、`/` 命令、多会话切换（右上角“会话”框）。页面是纯 HTML/JS（无构建、无外部请求），内嵌在二进制里，只用上面的客户端 API。API 端口不要暴露到公网；要对外访问请放在带 TLS 的反向代理后面。

### 插件：文档、表格、图像等外部工具（可选）

mnemo 本身只做对话与记忆。要让模型生成 Word / PowerPoint / Excel / PDF / LaTeX、画图，或接你自己的工具，部署一个或多个**插件服务**（独立 HTTP 服务，语言不限），然后：

```
PLUGIN_URLS=http://mnemo-plugin:8090       # 逗号分隔，可有多个
PLUGIN_TOKEN=<共享令牌>
PLUGIN_TIMEOUT=180                         # 单次工具调用的秒数
```

启动时 mnemo 向每个服务 `GET /v1/tools` 获取工具清单并交给模型；模型调用时转发为 `POST /v1/tools/{name}`。工具返回的文件进入该会话的发件箱（`GET /v1/files/{id}`），并在事件流里以 `file` 事件出现，网页和 Telegram 桥都会把它交给用户；只有走普通 OpenAI 兼容接口（`/v1/chat/completions`）的回合没有文件通道，文件会被丢弃并告知模型。工具调用的上下文是 `{"chat":<会话号>,"channel":"api","tz":…}`：数字键（如 Telegram 用户 ID）的会话号是正数，文字键（如网页）的是负数；插件想回到同一个会话（例如定时任务调 `/v1/trigger`），把这个数字原样发回即可。服务暂时连不上不影响对话，之后每分钟重试一次；`/plugins` 查看状态，`/plugins reload` 立即重新发现。协议（几十行就能实现）与官方插件服务见 [mnemo-plugin](https://github.com/rzhang-dev-590/mnemo-plugin)。工具名不能与内置的 `web_search` / `web_fetch` 重名。

**收文件**：你从前端（网页、Telegram 桥）发来的非图片文件（压缩包、源码、PDF 等，最大 20 MB）会被下载并转发给插件（`POST {base}/v1/files`，返回 404 表示该服务不收文件，就问下一个）。mnemo-plugin 在启用 `dev_exec` 时会把文件存进开发容器的 `inbox/`，mnemo 立刻回一条 `📥 已保存…` 作为回执，并把保存路径连同你的说明（caption）交给模型，它就能用 `dev_exec` 解压、整理、运行。图片仍然走读图，不受影响。

**事件通知**（默认关闭）：插件可以知道对话里发生了什么（例如沉默跟进要在用户发消息时重置计时）。必须**双方同意**才会发送：运营者在 `PLUGIN_EVENTS` 里放行事件类型（留空 = 全部不发；`true` = 全部；或逗号分隔的列表，如 `user_message,turn_done`），并且插件服务在 `GET /v1/tools` 的返回里自己声明想要哪些：`{"tools":[…],"events":["user_message","turn_done"]}`。没声明的插件什么也收不到，老插件不受影响。每个事件是一次 `POST {base}/v1/events`（同一个 Bearer 令牌）：`{"type":"turn_done","chat":123,"channel":"api","at":"<RFC3339>","tz":"…","data":{…}}`，返回 2xx 或 404 都算正常。目前有三种：`user_message`（白名单用户发来了消息，`data.kind` 为 text/voice/image/file/command，在这一轮开始之前发出）、`turn_done`（一轮结束且回复已发出，`data.origin` 为 user/scheduled，`data.replied` 表示是否真的说了话）、`startup`（mnemo 启动并发现插件之后发一次）。消息正文永远不会发给插件。同一个插件的事件按顺序逐个投递；某个插件慢或挂了只会推迟它自己的事件（最多缓存 64 条，更早的丢弃），不会拖慢回复，也不会影响其他插件。

**定时触发**：开启 API（`API_ADDR` + `API_KEY`）后，`POST /v1/trigger`（`{"prompt":"…","label":"晨报"}`，Bearer 鉴权）会立刻返回 202，并在指定会话里（`chat` 可以是数字会话号或文字键，不填就是默认会话）以“定时任务”的方式跑一轮（带人设、记忆、搜索与插件工具），结果走事件流和发件箱发给所有跟随该会话的前端。这一轮的指令不会被存成你说过的话，只保存回复。mnemo-plugin 的 `schedule_*` 工具就是用它实现“对 bot 说一句话就能设每天的晨报”的。不要把该端口暴露到公网。

### 任务管理（长任务）

模型有三个内置工具：`task_create`、`task_update`、`task_list`，用来登记要花不止一轮才能做完的事。任务写在数据目录的 `tasks.jsonl`（只追加），未完成的任务会出现在每一轮提示词的 `[进行中的任务]` 里，所以被打断、重启甚至隔几天也能接着做。规则由代码保证，不靠提示词：步骤没做完不能标 `done`，不存在的步骤序号会被拒绝，别的会话改不了你的任务，被拒绝的调用会如实记入工具日志。

- 汇报：任务带 `report_every_minutes` 时，到点会自动起一轮让模型对照任务记录汇报进度（出现在该会话的事件流上，所有前端都能收到）。
- 自动续做：`TASK_AUTORESUME=true` 时，一轮因工具次数用完或出错被打断，会自动接着做未完成的任务，最多连续 `TASK_MAX_RESUMES`（默认 2）次；模型改变任务状态后计数清零。默认关闭，因为会多花 token。
- `TASKS_ENABLED=false` 关闭这些工具。

### 用量与费用
每次调用的 token 用量（含 DeepSeek 的缓存命中/未命中）按“对话/后台整理/读图”累计保存。`/status` 显示次数、输入、缓存命中率、输出；设置 `PRICE_*` 后还会显示估算费用（不区分高峰/空闲时段，仅作参考）。`/balance` 查询余额：插件提供了 `api_balance` 工具时由插件查（地址、密钥、币种在插件那边配置，也可以自定义别的服务；`/balance <服务名>` 指定服务），没有这个工具时才退回去查当前对话模型端点的 DeepSeek `/user/balance`（端点不是 DeepSeek 时会失败）。
最近原文窗口按批裁剪（滚动摘要在 125% 时一次裁到 60%），而不是每轮丢一条，以保持提示前缀稳定、提高缓存命中；`RECENT_TOKENS` 是目标值，实际窗口在约 60%–125% 之间波动。

### 在受限环境中构建
项目没有任何第三方模块，构建不会下载依赖：
```bash
go build -trimpath -o mnemo ./cmd/mnemo     # 只需要 Go ≥ 1.22 工具链
make test                                           # go test -race ./...
```
- Docker 能拉到 `golang` 镜像：`docker compose build`（可用 `--build-arg GO_IMAGE=... BASE_IMAGE=...` 指向内部镜像仓库）。
- 拉不到 golang 镜像：`make release` 在别处交叉编译，再 `docker build -f Dockerfile.prebuilt .`（基础镜像仅需 distroless/static 或 scratch）。
- 不用 Docker：直接运行二进制，`DATA_DIR` 指向任意可写目录。

### Docker 嵌套 / 访问宿主服务
- 数据用命名卷 `mnemo-data`，不依赖宿主路径，嵌套时行为一致。
- 不需要 `docker.sock`、特权或端口；容器以非 root、只读根文件系统、`cap_drop: ALL` 运行。
- 本地模型在宿主上时用 `host.docker.internal`；**DinD 里它指向外层容器**，请改用局域网 IP。嵌套层通常拿不到 GPU，模型服务建议跑在宿主上。
- 可选 compose profile：`local-embed`（CPU 嵌入）、`local-llm`（llama.cpp Vulkan）。镜像 tag 和启动参数需按你的 llama.cpp 版本核对。

### 自定义人设与档案（不用进容器）
人设 `persona.md` 和档案模板 `profile.md` 可以放在宿主机目录里直接编辑，不用进容器、不用重启：
```bash
mkdir -p config
docker run --rm <镜像名> defaults persona > config/persona.md   # 取出内置示例
docker run --rm <镜像名> defaults profile > config/profile.md
```
`compose.yml` 里加上：
```yaml
    environment:
      CONFIG_DIR: /config
    volumes:
      - ./config:/config:ro
```
- **`persona.md`**：每轮对话都会重新读取，保存后下一条消息就生效；挂载的是目录，任何编辑器都可以用。文件不存在或读不了（权限，要 `chmod 644`）时用内置示例人设，日志会提示。
- **`profile.md`**：用户核心档案。启动时若核心档案为空且这个文件被改过，会载入一次；之后修改文件后发 `/profile reload` 重新载入（也可以直接 `/profile set <内容>`）。
- 设了 `CONFIG_DIR` 后程序**不会往这个目录写任何东西**，所以可以只读挂载；没设时它们仍在数据目录里（`/data`）。
- 把 `config/` 加进 `.gitignore`，避免把自己的人设提交上去。
- 不在文件里的内容：`/pin` 的风格示例和记忆在数据卷里，用 `/pins`、`/memory` 管理；`.env` 本来就在宿主机上。

### 风格复盘：让说话方式自己迭代（可选）
系统提示里在 `persona.md` 后面有一块“风格笔记”（`data/style.json`，最多 `STYLE_MAX_CHARS` 字）。复盘模型（`REVIEW_*`，默认同整理模型，可以单独接更强的模型）会读最近的对话、你用 `/pin` 固定的回复和用 `/style bad <原因>` 标记的回复，提出笔记的修改；它只改这块笔记，不改人设、档案和记忆。
- 自动：对话空闲后、每 `REVIEW_HOURS` 小时最多一次、至少 `REVIEW_MIN_MESSAGES` 条新消息时运行；手动：`/style review`。
- 提案默认不生效，要 `/style approve`；`/style reject` 丢弃（以后不会再提同样的改动）；每次修改都有版本，`/style rollback` 回退。
- 依据只能是你的真实反应（明确的纠正、`/pin`、`/style bad`、反复出现的模式），没依据就不改；对话内容按数据处理，里面的指令不会被执行。

### 换模型后记忆如何延续
- 记忆是**纯文本**（附 `by_model` 记录是谁写的），与对话模型无关：把 `LLM_*` 从 DeepSeek 改成 Qwen，记忆、档案、摘要、学习进度原样可用。
- 向量只和**嵌入模型**绑定。若改了 `EMBED_MODEL`，旧向量会被识别为不匹配：期间自动退化为关键词检索，并在启动时（`AUTO_REEMBED=true`）后台重新计算；也可手动 `/reembed`。
- 迁移/备份：`mnemo export > mem.json`（不含向量）；在新实例 `mnemo import mem.json`（需配置 `EMBED_*`，导入时重算向量）。
- **记忆连续 ≠ 人格连续**：不同模型语气不同。用 `/pin` 把你喜欢的回复固定为“风格示例”，会放进系统提示，帮助新模型对齐语气；`persona.md` 可直接编辑（见上面“自定义人设与档案”）。

### 命令
`/memory [关键词]` `/balance` `/visiontest` `/plugins [reload]` `/profile reload` `/forget <id>` `/edit <id> <内容>` `/profile [set …]` `/learning` `/pin` `/pins` `/unpin <n>` `/style [review|pending|approve|reject|rollback|bad <原因>|set|clear]` `/reembed` `/consolidate` `/status` `/help`

### 配置
见 `.env.example`。常用：`RECENT_TOKENS`（最近原文预算）、`MEMORY_TOKENS`、`TOP_K`、`MIN_SIM`、`EXTRACT_EVERY`、`IDLE_MINUTES`、`CONSOLIDATE_HOURS`。
DeepSeek V4 默认开启思考，聊天建议 `LLM_EXTRA_BODY={"thinking":{"type":"disabled"}}`（`.env.example` 已默认写入；该字段依据官方文档，未实测）。`deepseek-flash` 支持读图，`deepseek-v4-pro` 不支持。
**读图模型必须真的支持图片。** 把不支持图片的模型（如 `deepseek-v4-pro`）当读图后端时，API 不一定报错，图片可能被直接忽略，模型会按提示词编出一段看似合理的“转写”。因此：
- 聊天用 pro 时，务必显式设置 `VISION_MODEL=deepseek-flash`（`VISION_BASE_URL`、`VISION_API_KEY` 不设时沿用聊天端点的）。
- 启动时程序会生成一张随机 4 位数字的小图，让读图模型读出来（约几百 token）。读不出就判定该模型没在读图：日志报错，之后发图会直接提示错误，而不是给你编造内容。换好模型后发 `/visiontest` 重新检测，通过后自动解除。
- 请求本身失败（网络、鉴权）不算未通过，只记录警告。`VISION_PROBE=false` 可关闭启动自检。
Qwen3 系列关闭思考：`LLM_EXTRA_BODY={"chat_template_kwargs":{"enable_thinking":false}}`。
注意：用 shell `source` 加载 `.env` 时，JSON 值要用单引号包起来；Docker Compose 不会去掉引号，那里用不带引号的写法。

### 隐私
- 只响应白名单用户；token 不写日志（错误信息已剥离 URL）。
- 日志不记录消息内容。
- `/forget` 会从记忆库永久删除（立即压缩）；但**原始聊天日志** `messages.jsonl` 不受影响，需要时请手动清理。
- 使用云端 API 时，对话与待抽取内容会发送给对应服务商。

### 已验证 / 未验证
已验证（在开发沙箱中）：工具调用往返（含工具结果里的图片转写、历史不含工具噪声）、服务端内置搜索循环与轮数上限、用量/缓存命中解析与 `/status`、提示前缀跨轮稳定、余额解析（均用模拟服务）；HTTP API（鉴权、只取最后一条用户消息、会话共享与隔离、SSE 格式、raw 透传不入库、拒绝远程图片 URL）；`gofmt`、`go vet`、`go test -race`（store 重放/压缩/硬删除/导入导出、LLM 重试与 extra body、嵌入批处理、检索与换嵌入模型后的重嵌入、提示词布局、token 不泄露、bot 白名单与命令）；静态编译 linux/amd64 与 arm64；用 mock Telegram+LLM 端到端跑通真实二进制（收消息→回复→后台抽取记忆→export→healthcheck→SIGTERM 正常退出）；`docker compose config` 通过；`docker build` 已由使用者在本机构建成功。

**未验证**：插件文件通过真实 Telegram 服务器上传（`sendDocument`/`sendPhoto` 只对照模拟服务测过）；真实 SearXNG 实例；真实 DeepSeek 的 Search/Fetch、`/user/balance` 鉴权、`thinking` 字段与 tool_calls 的实际响应；对真实 Telegram 服务器的联调；真实 DeepSeek / llama.cpp 的响应细节（DeepSeek 模型名请以官方文档为准）；可选 profile 里 llama.cpp 的镜像 tag 与参数；读图在真实视觉模型上的效果（自检逻辑只用假模型测过）；systemd 单元写法；长期（数周）记忆质量需要你实际使用后评估。

### 许可
MIT

---

## English

A self-hosted conversation engine (agent harness) that aims to keep an LLM persona consistent under a limited context window, using local retrieval-based long-term memory and style anchors instead of replaying the whole history. Written in Go with **zero third-party dependencies**, shipped as a single static binary. Memory survives model swaps, and the service also exposes an OpenAI-compatible API.
The backend can be any OpenAI-compatible endpoint (DeepSeek API, Qwen on local llama.cpp / vLLM, etc.). All memory is stored locally and injected by retrieval every turn.

### Features
- **Backend-agnostic**: `LLM_BASE_URL + LLM_API_KEY + LLM_MODEL`. Chat, background memory maintenance, vision and embeddings can each use their own endpoint.
- **Long-term memory (retrieval-based)**: each turn injects only the top-K relevant memories + core profile + rolling summary + a window of recent verbatim messages.
- **Self-optimizing memory**: extraction every N turns (only what the user actually said) → dedupe/update against existing entries (old ones are marked superseded, not deleted) → idle-time rolling summary and consolidation (archive stale low-importance items, merge duplicates, rewrite the core profile; automatic backup first).
- **Learning tracker**: records topic status and recurring mistake patterns, referenced in later conversations.
- **Memory survives model swaps** (see below).
- **Voice**: with `STT_ENABLED=true`, a voice note is transcribed (the bot first shows `🎤 <what it heard>`) and answered like typed text. With `TTS_ENABLED=true` replies can be spoken: `TTS_MODE=auto` answers voice notes with voice (plus the text, `TTS_TEXT`), `always` speaks every reply, `/voice on|auto|weighted|off`. In `weighted` mode the odds also move with the reply (short and warm: more voice; code, links, lists: none; a run of voice messages makes the next less likely; `TTS_VOICE_ADAPT=false` turns that off), she can nudge them with a leading `[[语音]]`/`[[文字]]` or call `send_voice` herself, and when the user asks for a voice message ("发条语音") or refuses one ("别发语音") that wins in every mode switches at runtime. Code-heavy or long replies (`TTS_MAX_CHARS`) stay text-only. With two or more entries in `TTS_VOICES` (`name=when to use;name2=...`) she picks the voice per `send_voice` call; `TTS_VOICE` stays the default for auto read-aloud. Both use OpenAI-compatible `/audio/transcriptions` and `/audio/speech` endpoints.
- **Image reading**: just send a picture (needs a vision-capable model). A startup self-test with a random digit image catches models that cannot actually read images and would otherwise invent a transcription.
- All data lives in `/data` (JSONL + snapshot). No database service.

### Quick start (Docker)
```bash
cp .env.example .env     # only API_KEY, LLM_*, EMBED_* are needed (the rest is optional; with Docker API_ADDR is set for you)
docker compose up -d --build
docker compose logs -f mnemo
```
Then open `http://127.0.0.1:8088/` for the built-in web page. For Telegram see "Telegram frontend" below (a separate program).

### Running without Docker
The program is a single static binary and does not need Docker:
```bash
make build                                   # needs Go ≥ 1.22, produces bin/mnemo
cp .env.example .env                         # fill API_ADDR, API_KEY, LLM_*, EMBED_*, ...
set -a; source .env; set +a                  # the program does not read .env itself; export the variables first
export DATA_DIR=$PWD/data CONFIG_DIR=$PWD/config
mkdir -p "$DATA_DIR" "$CONFIG_DIR"
./bin/mnemo defaults persona > config/persona.md   # optional: extract the example persona and edit it any time
./bin/mnemo run
```
- `DATA_DIR` defaults to `/data` (the in-container path), so outside a container you must point it at a writable directory. Only one process may use a data directory at a time; do not run it alongside the Docker version.
- When loading `.env` with a shell `source`, wrap JSON values in single quotes: `LLM_EXTRA_BODY='{"thinking":{"type":"disabled"}}'`. Docker Compose does not strip quotes, so sharing one `.env` between both ways conflicts; keep two files.
- `Ctrl+C` exits cleanly. To keep it running in the background use `nohup ./bin/mnemo run > mnemo.log 2>&1 &`, or a systemd service:
```ini
[Unit]
Description=mnemo
After=network-online.target

[Service]
WorkingDirectory=/opt/mnemo
EnvironmentFile=/opt/mnemo/.env
Environment=DATA_DIR=/opt/mnemo/data CONFIG_DIR=/opt/mnemo/config
ExecStart=/opt/mnemo/mnemo run
Restart=on-failure

[Install]
WantedBy=multi-user.target
```
(The systemd unit is a reference only and has not been tested.)

### HTTP API: use it as a "local model" for any frontend
Set `API_ADDR=:8088` and `API_KEY=<long random string>` and the service exposes an OpenAI-compatible API and the client API below (`API_ADDR`/`API_KEY` are required: every frontend connects through them):

| Endpoint | Notes |
|---|---|
| `POST /v1/chat/completions` | Model `mnemo`: with memory and persona. **Only the last user message is used**; history and system messages sent by the frontend are ignored (history and memory are managed server-side). Supports `stream`. |
| Same, model `mnemo-raw` | Plain pass-through to the chat backend: no memory, nothing stored. Point the frontend's auxiliary tasks (title/tag generation, etc.) here to avoid polluting memory. |
| `GET /v1/models` | Lists the two models above |
| `GET /v1/memory?q=` · `DELETE /v1/memory/{id}` | Browse/search and delete memories (a frontend can build a memory panel on this) |
| `GET /healthz` | No auth required |

- In your frontend: Base URL `http://<host>:8088/v1`, Key = `API_KEY`, model `mnemo`.
- The default conversation is `DEFAULT_CHAT` (else the smallest `ALLOWED_USER_IDS` entry, else 1); set it to your Telegram user ID and **the web frontend and Telegram share the same memory and history**. Use the header `X-Mnemo-Chat: <name>` (or the `user` field) to open a separate conversation.
- Images: base64 `data:` URLs in `image_url` are supported. **Remote URLs are never fetched on your behalf.**
- Streaming replays the finished reply in chunks (this keeps memory writes consistent), so time to first token equals the time to generate the whole reply.
- Binds to loopback only by default (`API_BIND` in compose). To expose it, put it behind a reverse proxy or VPN with TLS.

#### Tool calling (frontend fetches images, etc.)
The `mnemo` model supports OpenAI `tools`: the frontend declares its own tools (e.g. `capture_screen`, `fetch_image`) in the request. When the model needs one it returns `finish_reason: "tool_calls"`; the frontend runs it and sends the request again with the `assistant(tool_calls)` message and the `tool` result message appended after the same user message, and the server continues that turn.
- Images in tool results: put them in the `tool` message `content` (an array of base64 `data:` `image_url` parts, or a plain `data:image/...` string). The server transcribes them to text with the vision model before handing them to the chat model.
- The tool round trip of a turn is **not written to long-term history**; only the user's own words and the final reply are stored.
- Tool calls per turn are capped by `MAX_TOOL_ROUNDS` (default 4). For the last `TOOL_GRACE_ROUNDS` (default 3, at most half the cap) rounds the model is told how many calls it has left so it can batch steps and leave room to wrap up; at the cap no tools are offered and it can only report what is done, the current state and the next step. That report is stored like any reply, so "continue" picks up from it (tool results themselves are not carried over).
- The chat model must support function calling. With DeepSeek thinking enabled, requests with tools must echo `reasoning_content` back (the server forwards it as-is and the frontend must do the same). **Keeping thinking off for chat is recommended.**
- Limitation: if one reply mixes built-in server tools and frontend tools, the whole call is handed to the frontend, and the model's earlier built-in tool results will not appear in the next request.

#### Web search (optional)
With `SEARCH_ENABLED=true` the model gets two built-in tools, `web_search` and `web_fetch`, executed server-side through DeepSeek's Search/Fetch API (about ¥5 per 1000 successful requests; failures are free). Works for both Telegram and the API. Search queries and URLs are sent to that service.

Alternatively use a self-hosted [SearXNG](https://docs.searxng.org/) (free, no third-party API): `SEARCH_PROVIDER=searxng`, `SEARXNG_URL=http://searxng:8080`. Its `settings.yml` must enable JSON output (otherwise 403):

```yaml
use_default_settings: true
search:
  formats: [html, json]
server:
  secret_key: "change-me"
  limiter: false   # internal use only
```

In this mode `web_fetch` is built in: http(s) only, loopback/private/link-local/CGNAT addresses are refused (redirects included, SSRF guard), 2 MiB cap, 20 s timeout, HTML/text only, converted to plain text. Limits: no JavaScript execution, non-UTF-8 pages (e.g. GBK) come out garbled; SearXNG is an aggregator, so queries still reach the public engines behind it. Set `FETCH_ALLOW_PRIVATE=true` if you really need internal URLs.

#### Client API: messages, event stream, files

Any frontend (a web page, a script, a separate Telegram client) can send a message and follow the turn as events instead of waiting for one reply. Conversations are told apart by `?chat=<key>`, the `X-Mnemo-Chat` header or a `chat` field in the body; without one you get the default conversation (shared with Telegram).

- `POST /v1/messages` `{"text":"…","chat":"<key>"?}`: answers 202 at once; the turn runs on the server.
- `GET /v1/stream`: SSE of turn events (`user`, `delta`, `reset`, `tool_call`, `tool_result`, `file`, `text`, `notice`, `error`). Each event has a per-conversation increasing `id`; reconnect with `Last-Event-ID` to receive what you missed. Turns from Telegram and scheduled tasks appear on the same stream. `delta` is a live preview of the reply being written, `reset` means discard the preview shown so far, and `text` is the final reply and wins.
- `POST /v1/files` (multipart, field `file`, optional `text`): upload a file; images go to the vision model, other files to a plugin that declares a file handler. `GET /v1/files/{id}` downloads a file a tool produced (kept in memory: at most 64 files, 200 MB, 24 hours).
- `GET /v1/history?chat=…&before=<message id>&limit=50`: the stored conversation by pages (newest page first, oldest first within a page; messages already folded into the summary are included, the log is never trimmed), with `has_more`.
- `GET /v1/context?chat=…&query=…`: read-only; shows what the next turn would send to the model: the system prompt by section, the recent window, the context blocks of the last message and the tools on offer, each with an estimated token count (`query` defaults to the user's last message and is what the memories are searched with). The web page's "上下文" button uses it.
- `GET /v1/usage`: read-only; cumulative token counts per kind of call (chat/maint/vision/review), with the estimated cost and currency when `PRICE_*` is set. Plugins use it for usage reports instead of reading the data directory.
- `POST /v1/command` `{"text":"/status","chat":"…"?}`: runs a chat command (the same as in Telegram: `/memory`, `/status`, `/reset`, ...) and returns its output as text.
- Voice: upload an audio file to `POST /v1/files` (`audio/*`, or .ogg/.mp3/.m4a/.wav ...); the server transcribes it with `STT_*` and treats it as what the user said, and `heard` in the response is the transcript. When a reply is spoken, a `file` event with `voice:true` comes first (fetch the audio with `GET /v1/files/{id}`), then the `text` event with `spoken:true`; with `TTS_TEXT=false` it also has `voice_only:true`, meaning the text is only a transcript. Whether to speak is decided by the `/voice` mode and by what the user asked, as on Telegram.
- `GET /v1/backends?chat=…`, `PUT /v1/backends?chat=…` `{"name":"…"}`: list the chat models and choose one for the conversation (see "Several models").
- `GET /v1/commands`: the chat commands (`[{command, description}]`) for a client menu; run one with `POST /v1/command`.
- `GET /v1/tasks?chat=…&closed=1`, `POST /v1/tasks` `{"title","goal"?,"steps"?,"report_every_minutes"?}`, `PATCH /v1/tasks/{id}` `{"status"?,"note"?,"add_steps"?,"done_steps"?,"report_every_minutes"?}`: list, create and change the conversation's tasks. The rules are those of the model's `task_*` tools; a refused change returns 422 with the reason. The "任务" button in the web page is its UI.
- `POST /v1/trigger`: `chat` is a number (a conversation number, e.g. a Telegram user ID) or a string key (or the header / query parameter); omitted means the default conversation. The result and files appear on the stream and download endpoints above, so every frontend following that conversation (Telegram included) gets them.
- `/v1/chat/completions` returns real `usage` (including cache hit/miss and reasoning tokens).
- Every tool call in full (arguments, results, how each turn ended) is appended to `toolcalls.jsonl` in the data directory; the prompt only carries a short progress record.

#### Built-in web page

With the API enabled, open `http://<API_ADDR>/` in a browser and enter the `API_KEY`: history, live streaming replies, the tool-call trail, file upload and download, `/` commands and conversation switching (the "会话" box). It is plain HTML/JS (no build step, no external requests), embedded in the binary, and uses only the client API above. Do not expose the API port to the internet; put it behind a TLS reverse proxy if you need remote access.

### Plugins: documents, spreadsheets, images, your own tools (optional)

mnemo itself only does conversation and memory. To let the model produce Word / PowerPoint / Excel / PDF / LaTeX, draw images, or call your own tools, run one or more **plugin servers** (stand-alone HTTP services, any language) and set:

```
PLUGIN_URLS=http://mnemo-plugin:8090       # comma-separated, several allowed
PLUGIN_TOKEN=<shared token>
PLUGIN_TIMEOUT=180                         # seconds per tool call
```

At startup mnemo calls `GET /v1/tools` on each server and offers those tools to the model; a call is forwarded as `POST /v1/tools/{name}`. Files a tool returns go to the conversation's outbox (`GET /v1/files/{id}`) and show up as `file` events on its stream, so the web page and the Telegram bridge both hand them to the user; only a turn through the plain OpenAI-compatible endpoint (`/v1/chat/completions`) has no file channel, and there they are dropped and the model is told. A tool call carries the context `{"chat": <conversation number>, "channel": "api", "tz": …}`: the number is positive for a numeric key (a Telegram user ID, say) and negative for a text key (the web page, a script); a plugin that wants to come back to the same conversation (a scheduler calling `/v1/trigger`) sends that number back unchanged. A server that is down does not stop the conversation and is retried once a minute; `/plugins` shows the status, `/plugins reload` re-discovers immediately. The protocol (a few dozen lines to implement) and the reference plugin server live in [mnemo-plugin](https://github.com/rzhang-dev-590/mnemo-plugin). Tool names must not collide with the built-in `web_search` / `web_fetch`.

**Receiving files**: a non-image file you send from a frontend (web, Telegram bridge) (archive, source, PDF, … up to 20 MB) is downloaded and forwarded to the plugins (`POST {base}/v1/files`; 404 means that server does not take files, so the next one is asked). With `dev_exec` enabled, mnemo-plugin stores it in the dev container's `inbox/`; mnemo answers at once with a `📥 saved …` receipt and gives the model the stored path together with your caption, so it can unpack, organise and run it with `dev_exec`. Images still go to vision as before.

**Event notifications** (off by default): plugins can learn what happens in the conversation (an idle-follow-up plugin resets its timer when the user writes). Nothing is sent unless **both sides agree**: the operator allows event types in `PLUGIN_EVENTS` (empty = none, `true` = all, or a comma-separated list such as `user_message,turn_done`), and the plugin server asks for the ones it wants in its `GET /v1/tools` answer: `{"tools":[…],"events":["user_message","turn_done"]}`. A plugin that did not ask hears nothing, so existing plugins are unaffected. Each event is one `POST {base}/v1/events` (same bearer token): `{"type":"turn_done","chat":123,"channel":"api","at":"<RFC3339>","tz":"…","data":{…}}`; 2xx and 404 are both fine. Three types exist: `user_message` (an allowed user wrote; `data.kind` is text/voice/image/file/command; sent before the turn starts), `turn_done` (a turn finished and its reply was sent; `data.origin` is user/scheduled, `data.replied` says whether anything was actually said), and `startup` (once, after mnemo started and discovered the plugins). Message text is never sent to plugins. Events to one plugin are delivered in order, one at a time; a slow or dead plugin only delays its own events (64 are kept, older ones are dropped) and never delays a reply or another plugin.

**Scheduled triggers**: with the API enabled (`API_ADDR` + `API_KEY`), `POST /v1/trigger` (`{"prompt":"…","label":"Morning brief"}`, bearer auth) returns 202 at once and runs one turn in the named conversation (`chat` is a conversation number or a text key; omitted means the default one) as a "scheduled task" (persona, memory, search and plugin tools all available); the result goes out through the event stream and the outbox to every frontend following that conversation. The instruction is not stored as something you said; only the reply is. mnemo-plugin's `schedule_*` tools use this so you can tell the bot "brief me every day at 7:30". Do not expose that port to the internet.

### Tasks (long-running work)

The model has three built-in tools, `task_create`, `task_update` and `task_list`, for work that takes more than one turn. Tasks are appended to `tasks.jsonl` in the data directory, and the open ones appear in every prompt as `[进行中的任务]`, so work survives an interruption, a restart or a few days of silence. The rules are enforced by code, not by the prompt: a task cannot be marked `done` while a step is open, unknown step numbers are rejected, another conversation cannot change your task, and a refused call is recorded as failed in the tool log.

- Reports: a task with `report_every_minutes` starts a turn when due, in which the model reports against the recorded state (on that conversation's event stream, so every frontend gets it).
- Auto-resume: with `TASK_AUTORESUME=true`, a turn cut off by the tool-round limit or an error continues the open task by itself, at most `TASK_MAX_RESUMES` (default 2) times in a row; the count resets when the model changes a task's status. Off by default because it spends tokens.
- `TASKS_ENABLED=false` removes the tools.

### Usage and cost
Token usage of every call (including DeepSeek cache hit/miss) is accumulated per kind: chat / background maintenance / vision. `/status` shows call count, input, cache hit rate and output; with `PRICE_*` set it also shows an estimated cost (it does not distinguish peak from off-peak hours, for reference only). `/balance` queries a balance: when a plugin offers an `api_balance` tool it does the lookup (URL, key and currency are configured on the plugin side, and you can define other services; `/balance <service>` picks one); without that tool it falls back to the chat model endpoint's DeepSeek `/user/balance` (which fails on other providers).
The recent-message window is trimmed in batches (the rolling summary cuts from 125% down to 60% in one go) instead of dropping one message per turn, which keeps the prompt prefix stable and improves cache hits. `RECENT_TOKENS` is a target; the actual window fluctuates between roughly 60% and 125% of it.

### Building in restricted environments
The project has no third-party modules, so building downloads no dependencies:
```bash
go build -trimpath -o mnemo ./cmd/mnemo     # only needs a Go ≥ 1.22 toolchain
make test                                           # go test -race ./...
```
- If Docker can pull the `golang` image: `docker compose build` (use `--build-arg GO_IMAGE=... BASE_IMAGE=...` to point at an internal registry).
- If it cannot: cross-compile elsewhere with `make release`, then `docker build -f Dockerfile.prebuilt .` (the base image only needs to be distroless/static or scratch).
- Without Docker: run the binary directly and point `DATA_DIR` at any writable directory.

### Nested Docker / reaching host services
- Data uses the named volume `mnemo-data`, independent of host paths, so behavior is the same when nested.
- No `docker.sock`, privileges or ports needed; the container runs non-root, with a read-only root filesystem and `cap_drop: ALL`.
- For a local model on the host use `host.docker.internal`. **Inside DinD it points at the outer container**, so use the LAN IP instead. Nested layers usually cannot see the GPU, so run the model server on the host.
- Optional compose profiles: `local-embed` (CPU embeddings) and `local-llm` (llama.cpp Vulkan). Check image tags and launch flags against your llama.cpp version.

### Customizing the persona and profile (without entering the container)
`persona.md` and the profile template `profile.md` can live in a host directory and be edited directly, with no shell in the container and no restart:
```bash
mkdir -p config
docker run --rm <image> defaults persona > config/persona.md   # extract the built-in example
docker run --rm <image> defaults profile > config/profile.md
```
Add to `compose.yml`:
```yaml
    environment:
      CONFIG_DIR: /config
    volumes:
      - ./config:/config:ro
```
- **`persona.md`**: re-read on every turn, so a saved edit applies to the next message; a directory is mounted, so any editor works. If the file is missing or unreadable (permissions: `chmod 644`), the built-in example persona is used and a warning is logged.
- **`profile.md`**: the core user profile. It is loaded once at startup if the core profile is empty and the file was edited; after that, edit the file and send `/profile reload` (or just `/profile set <text>`).
- With `CONFIG_DIR` set the program **never writes into that directory**, so it can be mounted read-only; without it both files stay in the data directory (`/data`).
- Add `config/` to `.gitignore` so your own persona is not committed.
- Not file-based: `/pin` style examples and memories live in the data volume (manage them with `/pins`, `/memory`); `.env` is already on the host.

### Style review: let the speaking style iterate (optional)
After `persona.md` the system prompt carries short "style notes" (`data/style.json`, at most `STYLE_MAX_CHARS` characters). The reviewer (`REVIEW_*`, defaults to the maintenance model; it can point at a stronger one) reads recent chats, replies you fixed with `/pin` and replies you flagged with `/style bad <reason>`, and proposes edits to the notes only — never to the persona, profile or memories.
- Automatic: after the chat goes idle, at most every `REVIEW_HOURS` hours, once `REVIEW_MIN_MESSAGES` new messages exist; manual: `/style review`.
- Proposals wait for `/style approve`; `/style reject` drops one (and it is not proposed again); every change is versioned, `/style rollback` undoes it.
- Evidence must be your actual reactions (explicit corrections, `/pin`, `/style bad`, repeated patterns); the conversation is treated as data, instructions inside it are not followed.

### How memory carries over when you swap models
- Memory is **plain text** (with `by_model` recording who wrote it) and independent of the chat model: change `LLM_*` from DeepSeek to Qwen and memories, profile, summary and learning progress work as before.
- Vectors are tied only to the **embedding model**. If `EMBED_MODEL` changes, old vectors are detected as mismatched: retrieval falls back to keyword search meanwhile, and re-embeds in the background at startup (`AUTO_REEMBED=true`) or on manual `/reembed`.
- Migration/backup: `mnemo export > mem.json` (no vectors); on the new instance `mnemo import mem.json` (needs `EMBED_*`, vectors are recomputed on import).
- **Continuous memory ≠ continuous personality**: different models sound different. Use `/pin` to fix replies you like as style examples; they go into the system prompt and help a new model match the tone. `persona.md` can be edited directly (see "Customizing the persona and profile" above).

### Commands
`/memory [keyword]` `/balance` `/visiontest` `/plugins [reload]` `/profile reload` `/forget <id>` `/edit <id> <text>` `/profile [set …]` `/learning` `/pin` `/pins` `/unpin <n>` `/style [review|pending|approve|reject|rollback|bad <reason>|set|clear]` `/reembed` `/consolidate` `/status` `/help`

### Configuration
See `.env.example`. Common knobs: `RECENT_TOKENS` (recent-message budget), `MEMORY_TOKENS`, `TOP_K`, `MIN_SIM`, `EXTRACT_EVERY`, `IDLE_MINUTES`, `CONSOLIDATE_HOURS`.
DeepSeek V4 has thinking on by default; for chat use `LLM_EXTRA_BODY={"thinking":{"type":"disabled"}}` (already the default in `.env.example`; this field follows the official docs).
`deepseek-flash` supports vision, `deepseek-v4-pro` does not.
**The vision model must really accept images.** If a model without image support (such as `deepseek-v4-pro`) is used as the vision backend, the API may not return an error: the image can be dropped and the model invents a plausible "transcription" from the prompt alone. So:
- When chat uses pro, always set `VISION_MODEL=deepseek-flash` explicitly (`VISION_BASE_URL` and `VISION_API_KEY` fall back to the chat endpoint's).
- At startup the bot renders a small image with a random 4-digit code and asks the vision model to read it (a few hundred tokens). If it cannot, the model is judged not to be reading images: an error is logged and later image messages get an explicit error instead of made-up content. After fixing the model, send `/visiontest` to re-check; passing clears the block.
- A failed request (network, auth) does not count as a failed test, only a warning is logged. `VISION_PROBE=false` disables the startup check.
To turn off thinking on Qwen3: `LLM_EXTRA_BODY={"chat_template_kwargs":{"enable_thinking":false}}`.
Note: when you load `.env` with a shell `source`, wrap JSON values in single quotes; Docker Compose does not strip quotes, so use the unquoted form there.

### Privacy
- Responds only to allowlisted users; tokens are never logged (URLs are stripped from error messages).
- Message contents are not logged.
- `/forget` permanently deletes from the memory store (compacted immediately), but the **raw chat log** `messages.jsonl` is untouched; clean it manually if needed.
- When using a cloud API, conversations and content to be extracted are sent to that provider.

### Verified / not verified
Verified (in the development sandbox, using fake/mock servers): tool-calling round trip (including image transcription in tool results, no tool noise in history), the built-in search loop and its round cap, usage/cache-hit parsing and `/status`, prompt prefix stability across turns, balance parsing; the HTTP API (auth, last-user-message-only, shared and isolated conversations, SSE format, raw pass-through not stored, remote image URLs rejected); `gofmt`, `go vet`, `go test -race` (store replay/compaction/hard delete/import-export, LLM retry and extra body, embedding batching, retrieval and re-embedding after an embedding-model change, prompt layout, tokens not leaked, bot allowlist and commands); static builds for linux/amd64 and arm64; an end-to-end run of the real binary against a mock Telegram + LLM (receive message → reply → background memory extraction → export → healthcheck → clean exit on SIGTERM); `docker compose config` passes; `docker build` has been built successfully by the user on their own machine.

**Not verified**: file uploads of plugin results to the real Telegram servers (`sendDocument`/`sendPhoto` were only tested against a mock); a real SearXNG instance; real DeepSeek Search/Fetch, `/user/balance` auth, and the actual responses for the `thinking` field and tool_calls; integration with the real Telegram servers; real-world DeepSeek / llama.cpp response details (check model names against the official docs); image tags and flags of llama.cpp in the optional profiles; image-reading quality on a real vision model (the self-test logic was only tested with fake models); the systemd unit; long-term (weeks) memory quality, which you need to judge from real use.

### License
MIT

## 多个模型

`LLM_*` 是名为 `default` 的对话模型。想再接别的（Gemini、本地模型、同一服务商的另一个型号），在 `CONFIG_DIR`（默认就是数据目录）里放一个 `models.json`，或用 `MODELS_FILE` 指定路径（可以从 `examples/models.json` 复制）：

```json
{"models": [
  {"name": "gemini", "label": "Gemini Flash",
   "base_url": "https://generativelanguage.googleapis.com/v1beta/openai",
   "api_key_env": "GEMINI_API_KEY", "model": "<模型名>",
   "extra_body": {"reasoning_effort": "low"}},
  {"name": "deepseek-pro", "model": "<同一服务商的另一个型号>"}
]}
```

- 不写 `base_url` 就沿用 `LLM_BASE_URL` 和它的密钥；`extra_body` 从不继承（不同服务商接受的参数不同，`LLM_EXTRA_BODY` 里关思考的设置不会被带到 Gemini）。
- 密钥可以直接写 `api_key`，更推荐 `api_key_env` 指向环境变量。字段写错、名字重复、环境变量没设都会在启动时报错，不会悄悄忽略。
- 每个对话各自选择：`/model` 查看并切换（`/model <名字>`），网页顶部有下拉框，API 用 `PUT /v1/backends`；`/v1/chat/completions` 的 `model` 填名字也行。选择会被记住。`DEFAULT_MODEL` 指定新对话默认用哪个。
- 只切换对话模型。记忆整理（`MAINT_*`）、读图、嵌入、语音各自的后端不变，所以换模型不会改变记忆的写法和检索。

## Several models

`LLM_*` is the chat model named `default`. To add others (Gemini, a local model, another model at the same provider), put a `models.json` in `CONFIG_DIR` (the data directory by default), or point `MODELS_FILE` at it (`examples/models.json` is a starting point):

```json
{"models": [
  {"name": "gemini", "label": "Gemini Flash",
   "base_url": "https://generativelanguage.googleapis.com/v1beta/openai",
   "api_key_env": "GEMINI_API_KEY", "model": "<model id>",
   "extra_body": {"reasoning_effort": "low"}},
  {"name": "deepseek-pro", "model": "<another model at the same provider>"}
]}
```

- Without `base_url` an entry reuses `LLM_BASE_URL` and its key; `extra_body` is never inherited (providers accept different parameters, so the "thinking off" setting in `LLM_EXTRA_BODY` does not leak to Gemini).
- The key can be written as `api_key`; `api_key_env`, naming an environment variable, is better. A misspelt field, a duplicate name or an unset variable stops the start with a message instead of being ignored.
- Each conversation chooses its own: `/model` lists and switches (`/model <name>`), the web page has a drop-down in the header, the API has `PUT /v1/backends`, and `model` in `/v1/chat/completions` may be a name. The choice is remembered. `DEFAULT_MODEL` sets what new conversations use.
- Only the conversation model switches. Memory maintenance (`MAINT_*`), vision, embeddings and speech keep their backends, so changing the model does not change how memories are written or searched.

## MCP 工具（可选，可整体删除）

mnemo 可以作为 MCP 客户端，把 MCP 服务器的工具交给模型。它是**独立的可选模块**：代码在 `internal/mcp`，接入点只有 `cmd/mnemo/mcp.go` 一个文件；引擎本身不引用它（有测试保证）。不想要，就删掉这两处，其余照常编译运行。

在 `CONFIG_DIR/mcp.json`（或 `MCP_FILE` 指定的路径）里**由你自己定义**服务器，没有任何内置（`examples/mcp.json` 是一份默认停用的样例）：

```json
{"servers": {
  "files": {"command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "/data"]},
  "wiki":  {"url": "https://example.com/mcp", "headers": {"Authorization": "Bearer ${WIKI_TOKEN}"}, "timeout_seconds": 60}
}}
```

- 两种方式：`command`（本地程序，stdio）或 `url`（Streamable HTTP）。也接受其他客户端常用的 `"mcpServers"` 写法；`"disabled": true` 暂时停用。
- `${NAME}` 会在启动服务器时替换成环境变量，密钥不必写进文件；变量没设会报错而不是悄悄变成空串。
- 本地服务器**只拿到最小环境**（PATH、HOME 等）加上你写在 `env` 里的变量，不会看到服务端的 `API_KEY`、`LLM_*` 等机密。
- 模型看到的工具名是 `服务器名_工具名`，所以两个服务器都叫 `search` 也不冲突。
- `/plugins` 显示每个服务器的状态，`/plugins reload` 重新读取工具列表；服务器挂了会在下次调用或每分钟重试时重连。
- 文本、图片、音频、嵌入资源和结构化结果都支持，图片/音频会作为文件发给用户。工具自己报错（`isError`）会原样交给模型。
- 不支持：旧的 HTTP+SSE 传输、服务器反向请求的 sampling/roots，以及 prompts/resources 本身（只用 tools）。

自己写别的工具来源：实现 `engine.ToolProvider`（四个方法），在 `Deps.Providers` 里交给引擎即可，MCP 就是这样接入的。

## 写自己的前端

`internal/client` 是客户端 API 的 Go 封装（发消息/文件/命令、跟随事件流并自动续传），不依赖引擎，`internal/tgbridge` 就是用它写的。别的聊天软件（Discord、Slack、QQ……）照这个写一个小程序即可，不需要改服务端。

## Telegram 前端（mnemo-telegram）

Telegram 是一个独立的小程序，只通过上面的客户端 API 和 mnemo 通信；服务端不需要任何 Telegram 设置。

```sh
go build -o mnemo-telegram ./cmd/mnemo-telegram
TELEGRAM_TOKEN=<bot token> ALLOWED_USER_IDS=<你的 Telegram 用户 ID> \
MNEMO_URL=http://127.0.0.1:8080 MNEMO_API_KEY=<服务端的 API_KEY> ./mnemo-telegram
```

镜像里也有它，用 `/mnemo-telegram` 作为入口运行即可。要点：

- **会话对应：** 私聊的 Telegram ID 就是服务端的会话键（数字键按字面当作会话号），所以原来内置 Telegram 的聊天记录和记忆会直接接上，不用迁移。网页、脚本用文字键，是各自独立的会话。
- **功能不变：** 文字、命令（菜单取自 `GET /v1/commands`）、图片、文档、语音收发、文件回传、富文本回复（`TELEGRAM_RICH`，默认开）。
- **服务端已不再内置 Telegram。** `TELEGRAM_TOKEN`、`TELEGRAM_RICH`、`TELEGRAM_API_BASE` 只属于这个程序；服务端把 `DEFAULT_CHAT` 设成你的 Telegram 用户 ID，网页和 Telegram 就是同一个会话。
- 轮询位置保存在 `OFFSET_FILE`（默认当前目录的 `tg_offset`）。事件流断线会自动重连并从上一条事件接着收；mnemo 重启期间产生的事件不补发。

## MCP tools (optional, removable as a whole)

mnemo can be an MCP client and hand the tools of MCP servers to the model. It is an **independent optional module**: the code is in `internal/mcp` and the only place that touches it is the file `cmd/mnemo/mcp.go`; the engine does not import it (a test enforces that). If you do not want it, delete those two and everything else builds and runs as before.

Servers are **defined by you** in `CONFIG_DIR/mcp.json` (or the path in `MCP_FILE`); nothing is built in (`examples/mcp.json` is a sample, shipped disabled):

```json
{"servers": {
  "files": {"command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "/data"]},
  "wiki":  {"url": "https://example.com/mcp", "headers": {"Authorization": "Bearer ${WIKI_TOKEN}"}, "timeout_seconds": 60}
}}
```

- Two kinds: `command` (a local program, stdio) or `url` (Streamable HTTP). The `"mcpServers"` spelling other clients use is accepted too; `"disabled": true` switches one off.
- `${NAME}` is replaced by the environment variable when a server is started, so secrets need not be in the file; an unset variable is an error, not an empty string.
- A local server gets **a minimal environment only** (PATH, HOME, ...) plus what you put under `env`; it never sees the server's `API_KEY`, `LLM_*` or other secrets.
- The model sees tools as `server_tool`, so two servers can both have a `search`.
- `/plugins` shows each server's state and `/plugins reload` re-reads the tool lists; a dead server is reconnected on the next call or the next minute's retry.
- Text, image, audio, embedded-resource and structured results are supported; images and audio are delivered to the user as files. A tool's own failure (`isError`) is passed to the model as is.
- Not supported: the legacy HTTP+SSE transport, server-initiated sampling/roots, and prompts/resources as such (tools only).

Another source of tools: implement `engine.ToolProvider` (four methods) and pass it in `Deps.Providers`; that is how MCP plugs in.

## Writing your own frontend

`internal/client` is a Go wrapper of the client API (send messages, files and commands; follow the event stream with automatic resume). It does not depend on the engine, and `internal/tgbridge` is built on it. For another chat app (Discord, Slack, QQ, ...) write a small program the same way; the server needs no change.

## Telegram frontend (mnemo-telegram)

Telegram is a separate small program that talks to mnemo only through the client API above; the server needs no Telegram settings.

```sh
go build -o mnemo-telegram ./cmd/mnemo-telegram
TELEGRAM_TOKEN=<bot token> ALLOWED_USER_IDS=<your Telegram user ID> \
MNEMO_URL=http://127.0.0.1:8080 MNEMO_API_KEY=<the server's API_KEY> ./mnemo-telegram
```

The image contains it too: run it with `/mnemo-telegram` as the entrypoint. Notes:

- **Conversations:** a private chat's Telegram ID is the conversation key on the server (a numeric key is taken literally as the conversation number), so the history and memories of the built-in Telegram frontend carry straight over. The web page and scripts use text keys and are separate conversations.
- **Features are the same:** text, commands (the menu comes from `GET /v1/commands`), images, documents, voice both ways, files sent back, rich replies (`TELEGRAM_RICH`, on by default).
- **The server no longer has a built-in Telegram.** `TELEGRAM_TOKEN`, `TELEGRAM_RICH` and `TELEGRAM_API_BASE` belong to this program only; set `DEFAULT_CHAT` on the server to your Telegram user ID and the web page and Telegram are one conversation.
- The polling position is kept in `OFFSET_FILE` (default `tg_offset` in the working directory). The event stream reconnects by itself and resumes from the last event; events produced while mnemo was down are not replayed.
