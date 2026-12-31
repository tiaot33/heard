# `heard` 整仓使用与端到端部署指南

本文面向想把 `heard` 整套语音记忆系统跑起来的个人用户与自托管部署者，按完整部署顺序把电脑采集端、服务端、外部录音源、可选本地推理节点、跨场声纹与 AI 助手串成闭环。

> **想让 AI 编程助手全自动安装并验收？** 直接阅读并喂入 [`docs/ai-install.md`](ai-install.md)（标准四步 Runbook：自动环境探测 → 三档方案确认 → 按档位确定性安装 → 自动化端到端验收）。服务端启动后也可直接在 Web 管理台「方案配置」页交互切换三档转写方案并零重启生效。

如需查阅单个组件的细粒度操作或全量配置参数，可按需跳转对应组件文档：
- 桌面端：[`apps/desktop/docs/usage.md`](../apps/desktop/docs/usage.md)
- 无头采集器：[`apps/recorder/docs/usage.md`](../apps/recorder/docs/usage.md)
- 服务端：[`apps/server/docs/usage.md`](../apps/server/docs/usage.md)
- 本地推理节点：[`apps/local-infer/docs/usage.md`](../apps/local-infer/docs/usage.md)

---

## 1. 先选一套适合你的部署方案

动工前先确定各组件跑在哪台机器上，避免配错地址和方向：

| 方案 | 组件分布 | 适合场景 | 需要准备 |
| --- | --- | --- | --- |
| **方案 A：单机全本机试用** | `apps/server` + `apps/desktop`（+ 可选 `apps/local-infer`）全跑在个人 Mac / 主机 | 快速体验完整链路、本地调试，不暴露任何公网端口 | 一台 macOS 14.4+ 或 Windows 10/11 电脑（Windows 端尚未实机实测） |
| **方案 B：低配 VPS + 电脑桌面端（主力推荐）** | `apps/server` 跑在 1C1G / 2C2G 公网 VPS；`apps/desktop` 跑在日常工作电脑；转写与摘要调云端 API | 7×24 全天候收录（支持录音豆自动拉取、手机随时查 MCP），电脑合盖不影响检索 | 1 台低配 VPS + 域名/HTTPS 反代 + 云端 ASR/LLM/Embedding API Key |
| **方案 C：公网 VPS + 家里本地推理节点（零转写费）** | 在方案 B 基础上，把家里 Apple Silicon Mac 跑起 `apps/local-infer`，通过 Tailscale / WireGuard 私有隧道与 VPS 互联 | 省去云端 ASR 按量费用、敏感音频不出私网，同时保留公网 VPS 的 7×24 收录与 MCP | 方案 B 基础上增加一台 Apple Silicon Mac（推荐 ≥ 16 GB 统一内存），并在 VPS 与该 Mac 上安装 Tailscale 或 WireGuard |
| **方案 D：无头命令行采集** | 用 `apps/recorder` 替代 `apps/desktop` | 只需要命令行脚本或后台 `daemon`，不需要图形托盘与设置窗 | 同方案 A/B/C，按 [`apps/recorder/docs/usage.md`](../apps/recorder/docs/usage.md) 替换第 3 步 |

> **先记住两条网络方向（最容易配反）**：
> 1. **采集端 → 服务端**：由 `apps/desktop` / `apps/recorder` **主动推送**音频到 `apps/server`（填 `apps/server` 的根地址，不要拼 `/api/v1/ingest/upload`）。
> 2. **服务端 → 本地推理端**：由 `apps/server` **主动调用** `apps/local-infer`（`apps/local-infer` 仅被动监听本地或 Tailscale 端口，从不主动连 `apps/server`）。

---

## 2. 第一步：部署并启动核心服务端（`apps/server`）

无论哪种方案，都先让 `apps/server` 跑起来并确认 `/healthz` 正常。

### 路径 2A：本机直接运行（方案 A）

需要 Go `1.27.3+`（建议同时安装 `ffmpeg` / `ffprobe` 用于双轨拆声道与音频时间探测）：

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
chmod 600 data/config.yaml
```

编辑 `apps/server/data/config.yaml`：
1. 将 `server.auth_token` 改为高强度随机密钥（记下它，后续电脑端、Web 管理台和 MCP 客户端都要填同一把密钥）。
2. 如走云端转写与摘要，按 `config.example.yaml` 注释填写 `asr`（**云端主力推荐**仅填 `asr.seed_api_key` 启用火山引擎 Seed-ASR 2.0 `volc.seedasr.auc`：国内直连免代理、原生支持中英混说 + 场内说话人分离 + 词级时间戳 + 热词、直接发送 Base64 音频无需公网 URL；也兼容 OpenAI / Deepgram）、`embedding`、`llm`（如计划改用第 5 步的本地推理节点，可先留空 `asr`，待第 5 步再配）。

启动并验证：

```bash
go run ./cmd/heard

# 另开终端验证
curl -fsS http://127.0.0.1:4327/healthz
# 预期输出：{"status":"ok"}
```

### 路径 2B：低配 VPS Docker + HTTPS 反代（方案 B / C）

```bash
cd apps/server
mkdir -p data
cp config.example.yaml data/config.yaml
# 编辑 data/config.yaml：
# 1. 设置高强度 server.auth_token 及云端 API（或稍后配置 local-infer）
# 2. 将 server.listen_addr 改为 "0.0.0.0:4327"、server.data_dir 改为 "/data"（或删除这两行以沿用容器默认值）
chmod 600 data/config.yaml
sudo chown -R 10001:10001 data

# 直接拉取 GHCR 多架构预构建镜像（推荐）：
docker compose pull && docker compose up -d
# 或本地源码构建：
# docker compose up -d --build

curl -fsS http://127.0.0.1:4327/healthz
```

> **公网安全要求**：不要把 `4327` 直接裸露在公网。在宿主机通过 Caddy 或 Nginx 反代到 `127.0.0.1:4327` 并开启 HTTPS：
> - 反代透传 `X-Forwarded-Proto: https`（服务端据此给 Web 原声播放 Cookie 加上 `Secure` 属性）；
> - 将反代单请求体大小上限放宽至至少 `512m`（与 `server.max_upload_bytes` 一致），避免长录音上传被截断。

官方统一镜像 `ghcr.io/tiaot33/heard-server:latest`（基于 `debian:bookworm-slim`）已内置 `heard-onnx-helper` 与经 SHA256 校验的 Silero VAD / WeSpeaker 模型，开箱即支持本地 Silero VAD 与跨场声纹识别（历史 `:onnx` 标签作为过渡别名指向同一镜像；详细部署命令见 [`apps/server/docs/usage.md`](../apps/server/docs/usage.md#2-在低配-vps-上通过-docker-部署)）。

---

## 3. 第二步：安装并连接电脑采集端（`apps/desktop` 或 `apps/recorder`）

### 使用原生桌面端（推荐）

1. **安装与启动**：
   - **macOS (Apple Silicon, 14.4+)**：从 GitHub Releases 下载 `Heard-<version>-macos-arm64.dmg` 拖入「应用程序」，或本地打包：
     ```bash
     ./apps/desktop/scripts/package-macos.sh --output-dir /tmp/heard-dist
     open /tmp/heard-dist/Heard.app
     ```
     未公证的 ad-hoc 版本首次启动如被系统拦截，先执行 `xattr -dr com.apple.quarantine /Applications/Heard.app`。
   - **Windows (x64, Win10 22H2+ / Win11，尚未真机实测)**：运行用户级安装器 `Heard-<version>-windows-x64-setup.exe`（免管理员、零 UAC）或解压便携包运行 `heard-desktop.exe`。
2. **连接 `apps/server`**：
   - 首次启动会自动弹出「Heard 设置」窗口。
   - **服务端地址**：填 `apps/server` 的**根地址**（本机填 `http://127.0.0.1:4327`，公网 VPS 填 `https://<你的域名>`；**不要**在末尾拼 `/api/v1/ingest/upload`）。
   - **访问 Token**：填第 2 步设置的 `server.auth_token`。
   - 点击 **「测试连接」** 确认显示绿色「已连接」，点击 **「保存设置」**。
3. **授予录音权限并开启自动录会**：
   - **macOS**：点击「允许麦克风」授权本地麦；系统音频权限会在首次开始录音时弹窗，按提示在「系统设置 → 隐私与安全性 → 录屏与系统录音」勾选 Heard。
   - **开启自动检测**：打开顶部「开会时自动录音」开关，之后打开腾讯会议、飞书、钉钉、Zoom、Teams 等软件会自动按需开录（默认关闭常驻预录，不常亮系统麦克风指示灯；如需会前预录可在高级设置中调大预录秒数），散会后自动封存并上传至 `apps/server`。

> 如需无头命令行运行，请参见 [`apps/recorder/docs/usage.md`](../apps/recorder/docs/usage.md)；`apps/desktop` 与 `apps/recorder` 共享同一份 `<data_dir>/config.json` 与 `outbox/`。

---

## 4. 第三步（可选）：接入外部录音豆与手机录音

电脑端覆盖不了手机通话和线下随身对话，可按实际硬件接入以下任意通道（均可同时开启，服务端在转写后自动用文本锚点去重并无损折叠与电脑双轨重合的副本）：

- **同步目录（`inbox/`）**：通过 iCloud / Syncthing / WebDAV 将外部音频放入 `apps/server` 数据目录下的 `inbox/`：
  - 放入 `inbox/plaud/` 或 `inbox/anker/` 会自动归类为 `offline_bean`，并从容器元数据和文件名还原真实录制时间；
  - 放入 `inbox/` 根目录归类为 `manual_import`。
- **网页手动上传**：打开 Web 管理台（`https://<你的域名>/`），进入「手动上传」拖拽音频文件。
- **安克录音豆自动拉取（`anker_lark`）**：在 `apps/server` 所在宿主机完成 `lark-cli` 登录授权，在 `apps/server/config.yaml` 中开启 `pullsync.anker_lark.enabled: true`（注：官方容器镜像不内置 `lark-cli`，使用安克同步建议宿主机直跑静态二进制）。
- **Plaud V2 自动拉取（`plaud`）**：在个人电脑执行一次 `npx @plaud-ai/cli@latest login`，再通过 Web 管理台「任务与同步 → 导入 Plaud OAuth Token」上传 `~/.plaud/tokens-identity.json`，并在 `apps/server/config.yaml` 中开启 `pullsync.plaud.enabled: true`（真实硬件绑定账号同步尚待补测）。

详细配置与排障步骤见 [`apps/server/docs/usage.md`](../apps/server/docs/usage.md#3-接入各类音频来源)。

---

## 5. 第四步（可选）：部署本地 ASR 推理节点（`apps/local-infer`）

采用**方案 C**（或方案 A 中想用本机 Apple Silicon Mac 跑免费离线转写）时，按**先推理端、后服务端**的两步顺序配置（推理节点需安装 `uv` 与 `ffmpeg`，即 `brew install uv ffmpeg`）：

### 5.1 在 Apple Silicon Mac 推理节点启动 `heard-local-infer`

支持**免 clone 直接从 Git 安装**（适合只跑推理节点的 Mac）；若已在本地 clone 仓库，也可改为 `uv tool install --force ./apps/local-infer`：

- **同机零配置（场景 1）**：在 Apple Silicon Mac 上安装并直接启动（0 参数、0 配置文件），默认监听 `127.0.0.1:8090` 并免 `api_key`；本机 `heard serve` 会自动安全探测并连接，无需任何配置：

```bash
uv tool install --force "git+https://github.com/tiaot33/heard.git#subdirectory=apps/local-infer"
HF_ENDPOINT=https://hf-mirror.com heard-local-infer
```

- **跨机部署（场景 2：VPS / PVE + 家里 Mac）**：安装后在 Mac 推理节点创建 `~/.config/heard-local-infer/config.yaml`（启动自动发现，无需传 `--config`）：

```bash
uv tool install --force "git+https://github.com/tiaot33/heard.git#subdirectory=apps/local-infer"
mkdir -p ~/.config/heard-local-infer
cat > ~/.config/heard-local-infer/config.yaml <<'EOF'
server:
  listen_addr: "100.x.y.z:8090" # 填推理节点本机的 Tailscale / 局域网 IP（切勿暴露公网）
auth:
  api_key: "replace-with-local-infer-secret" # 非回环监听必填独立随机密钥
EOF
chmod 600 ~/.config/heard-local-infer/config.yaml
```

启动并验证：

```bash
HF_ENDPOINT=https://hf-mirror.com heard-local-infer
curl -fsS http://127.0.0.1:8090/healthz
```

### 5.2 在服务端配置顶层 `local_infer:`（仅跨机需要）

编辑**服务端上的** `apps/server/config.yaml`，填写顶层 `local_infer:` 两行并重启 `apps/server`（无需手拼 `/v1`、无需配置 `asr.provider` 或含 `"diarize"` 的魔术模型名）：

```yaml
local_infer:
  url: "http://100.x.y.z:8090"
  api_key: "replace-with-local-infer-secret"
```

> `heard-local-infer` 空闲满 180 秒会自动终止隔离 MLX Worker 子进程归还 100% GPU/内存（主 HTTP 进程常驻约 30 MB）；若 Mac 合盖休眠，录音收件箱、Web 管理台与历史检索均不受影响，唤醒后可在 Web 管理台「任务与同步」一键重试积压任务。更多 LaunchAgent 常驻配置见 [`apps/local-infer/docs/usage.md`](../apps/local-infer/docs/usage.md)。

---

## 6. 第五步（可选）：标定与跨场声纹微调

即使不部署 `apps/local-infer`，`apps/server` 在官方统一 Docker 镜像（已内置 `heard-onnx-helper` 与 `/models/*.onnx`）或宿主机约定路径下会自动开启跨场声纹识别（`voiceprint.mode: "auto"`）：

1. **阶段 0 离线标定**：准备几段自己（覆盖电脑双轨与录音豆）和常联系人的真实音频，用 `apps/server/tools/onnx-helper/calibrate.py` 跑一次单核标定，取得适配你设备的 `high_threshold`、`low_threshold` 与 `margin`。
2. **在 `apps/server/config.yaml` 开启 `voiceprint`**：1C1G/2C2G VPS 推荐 `mode: "cli"`（短命子进程，算完即退、空闲零内存）；内存充裕可选 `mode: "http"` 连回环 Sidecar。
3. **回填历史会话**：重启 `apps/server` 后，在 Web 管理台「任务与同步 → 声纹引擎状态与维护」点击回填按钮为历史会话补算声纹。

完整命令与样本格式见 [`apps/server/docs/usage.md`](../apps/server/docs/usage.md#5-开启标定与回填跨场声纹识别)。

---

## 7. 第六步：接入外部 AI 助手与日常闭环

### 接入 Streamable HTTP MCP + `SKILL.md`

1. 在支持 Streamable HTTP MCP 的 AI 客户端（Claude、Cursor、Codex、Antigravity 等）添加远程 MCP：
   - **URL**：`https://<你的域名>/mcp`（或本机 `http://127.0.0.1:4327/mcp`）
   - **请求头**：`Authorization: Bearer <apps/server 的 server.auth_token>`
2. 加载仓库中的 [`packages/skill/SKILL.md`](../packages/skill/SKILL.md)，让 AI 遵守“先看单日时间轴/统计/概览、再分页拉原文、不篡改原始逐字稿、发现高频专有名词错字主动维护热词表”的守则。

### 推荐日常工作流

1. **无感录制**：开会由桌面端自动双轨录会上传，线下对话由录音豆同步入库。
2. **AI 查询与复盘**：随时问 AI「今天下午三点前后聊了什么」「这周开会时长与本人发言占比」「上个月谁提过报价」「通讯录里有哪些常联系人」「刚才的录音处理完了吗」，AI 可通过 `search_memories`（覆盖逐字稿与标题/摘要/关键结论）、`list_speakers`、`get_pipeline_status`、`get_voice_stats`（支持 IANA 时区自然周期统计）完成排查；遇到未知人物、误判分类、标签或需要修订摘要时会提交待审草稿（`propose_edit`）。
3. **集中人工审阅与小盘运维**：打开 Web 管理台（`GET /`），在「草稿审阅」试听代表语音片段后批量批准/拒绝改名和摘要草稿；在「说话人与声纹」认领跨场重复出现的未命名声音聚类（支持轮换试听与跨场语义推荐一键沿用，确认一次即自动追认其余场次）、合并重复人物或撤销误确认样本；在「热词表」补充项目专有名词；在「任务与同步 → 存储瘦身与 SQLite 热备份」定期清理 `media_or_noise` / 已折叠副本的原声文件释放低配 VPS 磁盘，并触发或定时生成 SQLite `VACUUM INTO` 热快照（便于宿主机配合 `rclone`/NAS 备份）。

---

## 8. 跨组件端到端排障速查

遇到问题时，先按数据链路定位故障归属组件：

| 现象 | 排查顺序与处理 |
| --- | --- |
| **桌面端测试连接报 `401 / 403`** | 核对桌面端「访问 Token」是否与 `apps/server` 实际生效的 `server.auth_token` / `HEARD_AUTH_TOKEN` 完全一致；修改 `server_url` 时需同时输入新 Token 或先点「清除 Token」。 |
| **桌面端上传报 `404` 或「目标不是 Heard 服务端」** | 检查桌面端「服务端地址」是否误填了 `/api/v1/ingest/upload` 或 `/mcp` 后缀——此处必须填 `apps/server` 根地址（如 `https://heard.example.com`）。 |
| **长录音上传失败或报 `413`** | 同时检查三处上限：反向代理请求体上限（Nginx `client_max_body_size`）、`apps/server` 的 `server.max_upload_bytes`（默认 512 MiB），以及若启用了 `local-infer`，其 `server.max_upload_bytes`（默认 512 MiB）和 6 小时解码上限。 |
| **录音成功入库但长期没有逐字稿** | 打开 Web 管理台「任务与同步」查看任务状态与 `last_error`：若未配置 ASR（`disabled`），请在 Web「方案配置」选择档位 1（Seed-ASR 2.0）或档位 2（`local-infer`）；若对接 `local-infer` 提示连接拒绝或鉴权失败，核对 `apps/server` 的 `local_infer.url` / `local_infer.api_key`（或 Web 档位 2 配置）与推理节点 `heard-local-infer` 的 `server.listen_addr` / `auth.api_key` 成对一致。 |
| **接 `local-infer` 时没有区分说话人或热词不生效** | 确认已通过顶层 `local_infer.url` / `local_infer.api_key`（或 Web「方案配置」档位 2，同机零配置自动探测）接入——该路径自动启用 `diarized_json` 说话人分离与热词透传，无需手写 `asr.model`。仅在手动走旧版 `asr.provider: openai_compat` 兼容接入时，才需确保 `asr.model` 包含 `"diarize"` 且不以 `"gpt-4o-transcribe-diarize"` 开头。 |
| **接 `local-infer` 时长录音转写超时或显存紧张** | `apps/server` 对接 `local-infer` 默认单窗切分 `10m`、单次 HTTP 超时 `10m`；若为 16 GB 统一内存 Mac 或想提速，可在 `~/.config/heard-local-infer/config.yaml` 将 `models.asr_model` 改为 `mlx-community/VibeVoice-ASR-4bit`，或在 `apps/server` 适当调小 `vad.max_episode_duration`。 |
| **录音里只有自己声音、对方是静音** | macOS 检查「隐私与安全性 → 录屏与系统录音」是否勾选 Heard（ad-hoc 版本覆盖升级后需重授）；Windows 若出现极端冲突告警，切网页版会议客户端或改用有线/USB 耳机。 |
| **同一场会录音豆和电脑端（或多个录音豆）都录了，界面只看到一条** | 这是正常的转写后跨设备文本去重无损折叠（双轨优先，无双轨时多个外部源按完整度自动择优为主会话）：在 Web 管理台勾选「显示重复副本」或进入主会话详情即可查看关联副本，必要时可一键点击「取消折叠」。 |
| **会话详情提示「检测到较明显外放回声串轨」** | 电脑端外放开会时远端语音串入了本地麦克风，服务端已自动去重左轨回声台词（不影响原音频与发言统计），建议下次开会佩戴耳机。 |
| **点击播放原声返回 `410 Gone` 或提示音频已清理** | 该会话属于 `media_or_noise` 或已折叠副本，原声 `.ogg` 已被磁盘瘦身清理，但逐字稿、AI 摘要与语义检索完整保留。 |
