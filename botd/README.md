# botd

一个跑在 QQ 群/私聊里的聊天机器人：Go 写的传输与会话层 + [NapCat](https://github.com/NapNeko/NapCatQQ)（OneBot 11）接入 + DeepSeek API 推理，带提示词分层、长期记忆、群管理、表情库、图片/语音，以及一个“会唱歌”的 `/sing` 子系统。

> 仓库里的 `prompts/` 是一套可直接跑的示例人设与群设定；`config.toml` 含密钥，已被 gitignore，请从 `config.example.toml` 复制。

## 功能

- **群聊 / 私聊**：@ 必回；普通消息按概率回复（默认 10%~15%），带冷却、冷场加成与问题加权，避免刷屏。
- **提示词分层**：`core.md` → 群/私聊设定 → 模式 → 人设，稳定前缀便于缓存；`/reload` 热重载，改完不用重启。
- **人设与模式**：22 个示例人设；`normal` / `dictator`（独裁）/ `dark`（黑暗）三种模式，持久化并在群内切换。
- **会话与记忆**：每个会话独立 JSON；超上下文自动压成摘要；`/remember`、`/forget`、`/facts` 维护长期记忆。
- **群管理**：禁言/解禁、设/撤管理员、撤回消息（可配置的群生效，禁言默认上限 10 分钟）。
- **表情库**：群里见到的图片自动入库，视觉模型打标；动图会先抽关键帧再标注；`/emo` 按关键词发。
- **图片**：搜索、抓取、裁剪/缩放/锐化、发送前视觉核对（`send_image`、`edit_image`）。
- **语音**：TTS 回复（按概率）、`/tts on|off` 控制；语音消息走 QQ 自带 ASR，首次失败会自动重试。
- **唱歌 `/sing`**：曲库点歌，三种后端（逐字 TTS 变调 / 本地 DiffSinger ONNX / WSL2 里的 SoulX-Singer 按谱面音高真唱）。
- **识谱**：`omr_jianpu` 用 Dolce CLI 把简谱图片转成 MusicXML 再进曲库；`/sing` 遇到库外歌名会自动找谱。
- **与其他 bot 对局**：猜 MC 生物 / 猜单词 / 猜成语等，自动补 @、对局中禁语音、命令必须最前。
- **定时任务**：cron 发提示词或字面消息（可 @ 指定人）。
- **健康检查**：定时问 NapCat 账号是否在线，异常时桌面通知并主动重连。

## 架构

```
cmd/botd/               程序入口：装配、消息主循环、工具、命令、cron、唱歌、健康检查
internal/core/          平台接口 Message / ImageAttachment、去重、内置命令表
internal/qq/            NapCat OneBot 11 WS：收消息、解析、节流、发送、群管、表情入库、游戏状态
internal/chat/          提示词加载（prompts/*.md）、会话存储、上下文压缩
internal/llm/           Chat Completions、看图、发图核对、摘要、网页搜索/抓取
internal/media/         图片抓取/搜索/编辑/缩略图、TTS、动图关键帧
internal/stickers/      表情库索引与存储
internal/sing/          唱歌：曲库、A/B 后端、MusicXML 解析、Dolce 识谱
prompts/                core.md / private.md / groups/<群号>.md / modes/<模式>.md / personas/<人设>.md
data/                   运行期数据（sessions、songs、stickers、qq 状态），默认 gitignore
```

## 快速开始

### 依赖

| 依赖 | 用途 | 是否必需 |
| --- | --- | --- |
| Go 1.25+ | 编译 | 必需 |
| [NapCat](https://github.com/NapNeko/NapCatQQ) + QQ NT | OneBot 11 接入 | 必需 |
| ffmpeg | 语音转 mp3、GIF 关键帧、图片编辑、唱歌变调 | 语音/图片/唱歌必需 |
| DeepSeek API key | 对话、看图标图、TTS、搜索 | 必需 |
| Python 3.10+ | DiffSinger 歌声合成 | 可选（`backend="diffsinger"`） |
| [Dolce CLI](https://github.com/lodebar2026/dolce/releases) | 简谱图片识谱 | 可选（`omr_jianpu`） |

### 1. 配置 NapCat

1. 装好 QQ NT 与 NapCat，登录机器人账号。
2. 在 NapCat 的网络配置里开 **OneBot 11 正向 WebSocket**，监听 `127.0.0.1:3001`（或你自定义的地址）。
3. 设置 token（`config.toml` 的 `[qq] token` 要与之一致；留空则不带鉴权）。

### 2. 配置 botd

```bash
cp config.example.toml config.toml
```

至少填这几项：

- `[qq] ws_url` / `token` / `allow_from`（允许私聊的 QQ）/ `group_allow`（允许工作的群）
- `[llm] api_key` / `base_url` / `model`
- `[chat] prompts_dir` / `sessions_dir`

`config.toml` 已在 `.gitignore` 里，**不要提交**。

### 3. 构建

```bash
# macOS / Linux
go build -trimpath -ldflags "-s -w" -o botd ./cmd/botd

# 交叉编译 Windows
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o botd.exe ./cmd/botd

# Windows 上也可以直接跑构建脚本（会顺带复制 prompts 与示例配置）
.\build-windows.ps1
```

### 4. 运行

```bash
./botd -config config.toml
```

- `-relabel-stickers`：启动时把表情库全部重新打标（会调用视觉模型，较慢）。
- 日志默认走 stdout；常驻部署时重定向到文件，例如 `./botd -config config.toml >> logs/botd.out 2>&1`。

### 5. 平台备注

**macOS**：`launchd` 或 `nohup` 常驻；TTS/唱歌依赖系统 `ffmpeg`（`brew install ffmpeg`）。

**Windows**：

- 用 `schtasks` 建“登录时启动”的计划任务，并用 `powershell -WindowStyle Hidden` 包一层，避免每次登录弹控制台。
- `[sing] diffsinger_python` 指向 Python 解释器（如 `D:/Anaconda3/python.exe`）；`diffsinger_providers` 可设 `DmlExecutionProvider`（DirectML，免 CUDA）或 `CUDAExecutionProvider`。
- 睡眠/合盖策略：插电时把“关闭盖子”设为“不采取任何操作”，并关闭“电池上禁止启动任务”。

## 配置说明

`config.toml` 主要字段：

| 段 | 字段 | 说明 |
| --- | --- | --- |
| `[qq]` | `ws_url` / `token` | NapCat OneBot WS 地址与鉴权 |
| | `allow_from` | 允许私聊的 QQ（逗号分隔） |
| | `group_allow` | 允许工作的群；列出的群内所有成员都可触发 |
| | `admin_ids` | 管理员 QQ（命令与 `/sing` 等权限） |
| | `bot_peers` | 其他机器人 QQ，用于对局 |
| | `moderation_groups` | 开启群管的群号 |
| | `reply_probability` / `reply_prob_min` / `reply_prob_max` | 回复概率基准与上下限（%） |
| | `reply_cooldown` | 两次回复的最短间隔（秒） |
| | `voice_probability` | 回复走语音的概率（%） |
| `[llm]` | `base_url` / `api_key` / `model` | OpenAI 兼容接口 |
| `[tts]` | `enabled` / `voice` / `probability` / `max_chars` | 语音合成 |
| `[stickers]` | `dir` / `max` / `auto_label` | 表情库 |
| `[chat]` | `persona` / `prompts_dir` / `sessions_dir` | 人设与提示词、会话目录 |
| | `history_max_tokens` / `keep_recent_messages` / `summary_max_chars` | 压缩阈值、保留条数、摘要长度 |
| `[sing]` | `enabled` / `backend` | 唱歌开关；`tts` / `diffsinger` / `soulx` |
| | `ffmpeg` / `cache_dir` / `max_seconds` / `cooldown_seconds` | 路径、缓存、时长上限（0=不限）、点歌冷却 |
| | `diffsinger_dir` / `diffsinger_python` / `diffsinger_steps` / `diffsinger_providers` | DiffSinger 后端 |
| | `soulx_url` | SoulX 服务地址（默认 `http://127.0.0.1:9898`） |
| | `dolce_bin` / `song_file` | 识谱 CLI、曲库 JSON |
| `[health]` | `interval_seconds` / `disabled` / `auto_heal` / `napcat_container` / `docker_desktop_path` | 账号健康检查与容器自愈 |

`[[cron]]` 可写多条：

```toml
[[cron]]
cron = "0 8 * * *"
message = "/签到"          # 字面消息
at = 123456789             # 可选，发一条 @

[[cron]]
cron = "0 18 * * 1-5"
prompt = "下班了，发一条整活消息"   # 走模型生成
group_id = 123456789
```

## 命令

命令默认只对管理员开放高权限操作；`/help` 会按权限隐藏不可用条目。

| 命令 | 说明 |
| --- | --- |
| `/new`、`/reset` | 新会话 / 清空当前会话记录 |
| `/list`、`/switch`、`/name` | 列出、切换、重命名会话 |
| `/status` | 会话与运行状态 |
| `/abs` | 查看本群对话摘要（群聊） |
| `/persona [名字]`、`/reload` | 查看/切换人设；重读 prompts（管理员） |
| `/facts`、`/remember <内容>`、`/forget <序号\|内容>` | 长期记忆 |
| `/emo [关键词]` | 从表情库发一张 |
| `/tts on\|off` | 本会话语音开关 |
| `/sing [序号或曲名]` | 点歌；不带参数列出曲库 |
| `/compress` | 立即压缩旧消息 |
| `/scope`、`/mode`、`/game`、`/bots` | 群聊范围、模式、对局、学到的机器人 |
| `/mute`、`/unmute` | 群管禁言/解禁（管理员） |
| `/help [命令]` | 命令列表或单条细节 |

与别的 bot 对局时，开局用 `[game:start:<QQ>]` 标记，猜词命令要放消息最前面并带 `[at:QQ]`；对局期间 bot 只发文字。

## 提示词与人设

- `prompts/core.md`：所有人设共用（认人、群管规则、工具用法、游戏规则）。
- `prompts/private.md`：私聊补充。
- `prompts/groups/<群号>.md`：群设定（成员称呼、群规等）。
- `prompts/modes/<模式>.md`：`normal` / `dictator` / `dark` 的额外约束。
- `prompts/personas/<名字>.md`：人设。文件名即 `/persona` 的名字。

改完在群里发 `/reload`（管理员）即可生效；新增人设/模式同理。

## 唱歌子系统

`/sing` 会把歌名解析成“音符 + 歌词”，逐字/逐音素合成后拼成一首。音符格式是 `MIDI 音高 + 拍数 + 单字歌词`，歌词 `-` 表示拖腔（延续上一个字）。

### 曲库格式

`data/songs/songs.json`（路径由 `[sing] song_file` 指定），支持多版本同名歌（用 `歌手` 区分）：

```json
{
  "songs": [
    {
      "name": "小星星",
      "artist": "",
      "bpm": 100,
      "notes": [
        {"midi": 60, "beats": 1, "lyric": "一"},
        {"midi": 60, "beats": 1, "lyric": "-"}
      ]
    }
  ]
}
```

曲库热加载：改完文件，下一次 `/sing` 自动读取，不用重启。也可以让模型用 `add_song` 工具加（仅管理员），或直接对 bot 说歌名让它自己搜谱（`image_search` → `omr_jianpu` → `add_song`）。

### 后端 A：逐字 TTS 变调（默认）

- 每个字调一次 TTS，测出基频后按目标音高变调，再按拍长裁剪拼接。
- 零额外模型，依赖 ffmpeg，音色就是 `[tts] voice`。
- 生成后缓存到 `data/songs/<歌名>-<voice>-v2.mp3`。

### 后端 C：SoulX-Singer（WSL2 + CUDA，效果最好）

按谱面音高逐字演唱（不是变调念唱），需要 Windows + WSL2 + NVIDIA 显卡。模型和运行环境放在 WSL2 里，bot 通过 `http://127.0.0.1:9898` 调用（Windows 访问 WSL 的 `127.0.0.1` 是自动转发的）。

1. 按 [astrbot_plugin_feiyu_voice](https://github.com/Esmerubphire/astrbot_plugin_feiyu_voice) 的 `server/setup_runtime.py` 装好 `--backend cuda --engine svs` 的运行时，并从 ModelScope 拉 `Esmerubphire/FeiyuVoice-SoulX-Singer` 到 `server/models/`。
2. 先跑一次 `preprocess.pipeline` 生成参考音色（`prompt_wav` + `metadata.json`），把两者固化到 `~/svs-prompt/`。
3. 把仓库里的 `internal/sing/soulx_service.py` 和一份 `config.json` 放到 `~/svs-service/`：

```json
{
  "port": 9898,
  "device": "cuda",
  "python": "/home/<user>/.local/share/feiyu-voice/cuda/svs/venv/bin/python",
  "source": "/home/<user>/.local/share/feiyu-voice/cuda/svs/source",
  "model": "/home/<user>/feiyu2/server/models/SoulX-Singer/model.pt",
  "prompt_wav": "/home/<user>/svs-prompt/vocal.wav",
  "prompt_meta": "/home/<user>/svs-prompt/metadata.json",
  "phoneset": "<source>/soulxsinger/utils/phoneme/phone_set.json"
}
```

4. 用 systemd 用户服务常驻（WSL 里 `loginctl enable-linger $USER`，否则 ssh 一断进程就被收走）：

```ini
# ~/.config/systemd/user/soulx.service
[Unit]
Description=SoulX Singer HTTP service
After=network.target
[Service]
Type=simple
WorkingDirectory=/home/<user>/svs-service
ExecStart=/home/<user>/.local/share/feiyu-voice/cuda/svs/venv/bin/python /home/<user>/svs-service/soulx_service.py
Restart=always
RestartSec=3
[Install]
WantedBy=default.target
```

`systemctl --user enable --now soulx` 后 `curl http://127.0.0.1:9898/health` 应返回 `{"ok":true}`。`config.toml` 里设 `backend = "soulx"`、`soulx_url = "http://127.0.0.1:9898"`，重启 botd。

`POST /render` 接收 `{"syllables":[{"ch":"窗","midi":76,"ms":789}, ...]}`，把每个字按给定音高和时长唱出来；曲库里的 `-`（一字多音）会并入前一个字的时长。渲染一首 50 秒的歌约 1 分钟，结果缓存在 `data/songs/<歌名>-soulx-v1.mp3`。

### 后端 B：DiffSinger（本地 ONNX）

1. 参照 [HighCWu/DiffSinger-ONNX-Infer](https://github.com/HighCWu/DiffSinger-ONNX-Infer) 下载模型与仓库，放到 `data/diffsinger/onnx-infer/`（需含 `model/fs2.onnx`、`p_sample.onnx`、`pe.onnx`、`q_sample.onnx`、`vocoder.onnx`、`config.yaml` 与 `infer.py`）。
2. 准备 Python 环境（onnxruntime、librosa、soundfile、pypinyin、pycwt、PyYAML、tqdm）。
3. `[sing] backend = "diffsinger"`，填好 `diffsinger_dir` / `diffsinger_python` / `diffsinger_steps`。
4. 可选 `diffsinger_providers`：NVIDIA 用 `CUDAExecutionProvider`（装 onnxruntime-gpu），Windows 免 CUDA 用 `DmlExecutionProvider`（onnxruntime-directml）。

渲染是“一次性子进程”：唱歌时起进程、结束即退，空闲不占内存。长歌会按 9.5 秒自动分块再拼接（模型位置编码上限约 10.6 秒）；每多一块首次渲染多约 20 秒，缓存后秒回。

**已知坑**：原版 `infer.py` 用 `librosa.note_to_midi` 转换音名，librosa 的惰性导入会拉起 numba 的磁盘缓存，在 Windows 上以子进程方式被 botd 拉起时会卡死（`preprocess_input` 里无限等待，3 分钟超时）。把该调用换成本地小函数并删掉 `import librosa` 即可：

```python
_NOTE_SEMITONES = {'C': 0, 'D': 2, 'E': 4, 'F': 5, 'G': 7, 'A': 9, 'B': 11}

def _note_to_midi(name):
    import re as _re
    m = _re.fullmatch(r'([A-Ga-g])([#b]?)(-?\d+)', name.strip())
    if not m:
        raise ValueError('bad note name: ' + name)
    midi = _NOTE_SEMITONES[m.group(1).upper()]
    if m.group(2) == '#':
        midi += 1
    elif m.group(2) == 'b':
        midi -= 1
    return (int(m.group(3)) + 1) * 12 + midi
```

### 简谱识谱（Dolce）

`omr_jianpu` 工具会调用本地 Dolce CLI，把简谱图片转成 MusicXML 再解析成曲库条目；`[sing] dolce_bin` 指向 Dolce 可执行文件。适合“找到一张简谱图但没有 MIDI”的场景。

## 开发

```bash
go vet ./...
go test ./...
go test ./internal/qq -run TestName -v
```

- 新增平台：实现 `internal/core.Platform`（`Name`/`Start`/`Reply`/`Send`/`Stop`），按需实现 `ImageSender`、`AudioSender`、`Moderator`、`ChatStateProvider` 等可选接口。
- 新增工具：在 `cmd/botd/main.go` 的 `toolDefs` 加定义，在 `runTool` 加分支；管理类工具记得校验 `b.isAdmin(senderID)`。
- 新增命令：`internal/core/core.go` 的 `builtinCommands` 加名字（跳过回复节流），`handleCommand` 加 case，`helpEntries` 补说明。
- 新增人设/模式/群设定只需要加 markdown 文件，`/reload` 生效。

## 部署与安全

- `config.toml`、`data/`、`logs/`、`.ssh/` 都已 gitignore；不要把 token、API key 提交进仓库。
- NapCat 的 OneBot WS 建议只监听本机或私网；如果暴露到公网，务必设置 token。
- Linux 可用 systemd，macOS 用 launchd，Windows 用计划任务（隐藏窗口启动）。
- 健康检查：botd 每 `interval_seconds`（默认 60）调一次 `get_status`；连续失败或 QQ 掉线时发桌面通知并重连 WS。`auto_heal = true`（仅 Windows）会在 NapCat 不可达时先 `docker start <napcat_container>`，Docker 引擎也不在时用 `docker_desktop_path` 拉起 Docker Desktop；两次自愈至少间隔 2 分钟。通知走 macOS `osascript` / Windows 气泡。
- 想换机器时，需要带走：`config.toml`、`prompts/`、`data/sessions`、`data/songs`、`data/stickers`、`data/qq`（状态）、`data/mood.json`，以及 DiffSinger 模型目录。

## 已知限制

- 私聊只对 `admin_ids` 开放；其他人会被礼貌拒绝。
- 模式（正常/独裁/黑暗）是全局单例，不是按群保存。
- 语音转写依赖 QQ 自带 ASR；刚发出的语音第一次可能拿不到结果，已做多次重试。
- 动图 WebP 不支持（stdlib 无动画 WebP 解码）；GIF 走关键帧。
- 歌声合成的音色取决于 DiffSinger 模型（示例只有 Opencpop 单人女声），换音色需要相应模型。
- 视觉模型读简谱/谱面存在不确定性；`add_song` 只校验结构（字数=音数、时长、重名），不保证旋律正确。
- 回复是概率性的，群里很多消息按设计不会回；@ 一定回。
