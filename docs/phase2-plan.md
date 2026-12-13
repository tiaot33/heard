# 二阶段开发流程与分 Issue 交付计划

> **当前执行进度（截至 2026-12-13，`main` `b642a67`）**：**Wave 0 ~ Wave 4 全部 10 个开发 Issue 均已合入 `main`**（#7、#10、#8、#3、#4、#11、#12、#9、#13、#14，父 Issue #2、#5、#6 均已关闭），`apps/server`、`apps/recorder`、`apps/desktop` 单元测试全绿。当前仅剩外部硬件实测补跑项：**#4 / #9 的 Windows 真机 Live & Perf 实测**，以及 **#14 在已绑定硬件的 Plaud 账号下的 Live 联调**。

本文档把二期 5 个主题 Issue（#2、#3、#4、#5、#6）拆解为 10 个一一对应单 PR 的 GitHub Issue（沿用单 PR 粒度的 #3、#4，新增共用底座 #7，并在父 Issue #2、#6、#5 下挂载子 Issue #8 到 #14）。本文档只规划交付顺序、文件边界与验收门禁，不包含业务代码实现，也不附加排期。

## 1. 当前基线与未验证边界

基于 `main`（`8e97810`）在当前 macOS arm64 环境实测得到以下基线：

- 工具链版本：`go 1.27.3`、`rustc 1.100.1`、`node v24.22.1`、`ffmpeg 9.1`。
- 服务端测试基线：`cd apps/server && go test ./... -count=1` 全部 13 个包通过（最慢包 `internal/search` 4.42s，`internal/pipeline` 3.81s）。
- 采集端测试基线：`cd apps/recorder && cargo test` 126 个测试全部通过（31.71s，含 30 分钟 WAV 流式上传 RSS 低于 100 MB 断言）。
- 本地 Opus 探针实测：2 秒 48 kHz 16-bit 立体声 WAV 为 384,044 字节；`libopus` 48 kbps `mapping_family=0` 输出 18,334 字节（20.9 倍压缩），`mapping_family=255`（2 条非耦合单声道流）输出 9,183 字节（41.8 倍压缩）；单侧 440 Hz 正弦波下两档右声道均无串音。
- 当前工作区有 4 个已修改但未提交的规划文档（`AGENTS.md`、`README.md`、`apps/recorder/README.md`、`docs/architecture.md`）以及本文档。

以下外部条件在当前机器上尚未实测，必须在对应 Issue 开工前或实机阶段补齐证据：

- 宽带双轨人声经 Opus 编码后的左右串音隔离度，以及 Safari / Chrome `<audio>` 对 `mapping_family=255` 的播放兼容性（在 #3 实测）。
- 桌面壳实际空载 RSS、安装包体积与 macOS TCC 权限表现（在 #8 原型阶段实测）。
- Windows 10 22H2 / Windows 11 真机 WASAPI Process Loopback、New Teams 静音降级与蓝牙 HFP 表现（本机为 macOS，需在 Windows 真机或虚拟机完成 #4 的 Live 与 Perf 验证）。
- 本机尚未安装 `lark-cli` 与 `@plaud-ai/cli`，安克录音豆妙记过滤字段及 Plaud 国行 `plaud.cn` 账号兼容性尚未实测（分别阻塞 #13 与 #14 开工）。

## 2. 二阶段单 Issue 固定开发流程

每个可交付 Issue 对应一个独立 PR，并按以下 6 步推进，上一步不通过不进入下一步：

1. 建立干净工作树：独立轨道可并行开独立 worktree，共享同一文件的 Issue 严格按依赖图串行。
2. 先用原型或探针消解未知：涉及协议兼容性、桌面壳选型或第三方 CLI 返回字段的分叉，先在临时目录跑通最小验证脚本拿到实测数据。
3. 先测 `main` 基线再改代码：先记录该 Issue 对应 Perf 指标在当前 `main` 的基线值，再按失败测试、最小实现、测试全绿的顺序推进。
4. 过三道验收门禁：同一 PR 必须逐项打勾 **Unit**（单元测试）、**Live**（真实端到端场景与明确通过谓词）和 **Perf**（实测对比基线且未触碰失败红线）。
5. 跨模型只读审查与清理：写完代码后运行 read-only 审查（`/interrogate`）并清理多余注释和防御性冗余代码。
6. 人工评审与合入：交互类或架构选型类 Issue（标记为 Review-gated）等待操作者亲自审阅后再合入 `main`；合入后下游 Issue 基于最新 `main` 变基启动。

## 3. 最快交付波次与依赖图

按关键路径与零文件冲突原则，10 个开发 Issue（加上前置文档提交）压缩为 5 个并行波次（Wave 0 到 Wave 4）。核心提速策略有三条：尽早合入 #7 释放 3 条 recorder 并行线，尽早推进 #10 到 #12 走完 `migrations.go` 串行链，把需要人工拍板的 #8 提前到 Wave 2 避免卡住 #9。

父子 Issue 结构：

- 独立与共用 Issue：#7（recorder 底座）、#3（Opus 编码压缩）、#4（Windows 双轨内录）。
- 父 Issue #2（双端桌面界面）：子 Issue #8（原型与定案）、#9（正式实现）。
- 父 Issue #6（错字治理）：子 Issue #10（个人热词表与 ASR 透传）、#11（LLM 稀疏词级 Patch 校对）。
- 父 Issue #5（安克与 Plaud 集成）：子 Issue #12（统一 Pull 底座与 `inbox/` 增强）、#13（安克 `lark-cli` 适配器）、#14（Plaud V2 适配器）。

| 波次 | 并行执行的 Issue | 关键路径作用 | 当前状态 |
|---|---|---|---|
| Wave 0 | 文档收口提交（不建 Issue） | 提交 5 个规划文档清理 `main` 工作区，立刻解锁双轨 | **已完成**（`90f1b5c`） |
| Wave 1 | #7、#10 | 同时打通 recorder 公共底座与 server migration v4 | **已完成**（已合入 `main`） |
| Wave 2 | #8、#3、#4、#11 | 最大并发度（4 路并行），原型提前评审且同步推进 migration v5 | **已完成**（PR #15/#16/#18 及 #11 合入 `main`；#4 待 Windows 真机实测） |
| Wave 3 | #9、#12 | 落地双端桌面界面，并打通 migration v6 与统一 Pull 底座 | **已完成**（PR #17/#19 合入 `main`；#9 待 Windows 真机实测） |
| Wave 4 | #13、#14 | 双硬件拉取适配器并行收尾 | **已完成**（PR #20 / PR #21 合入 `main`，父 Issue #5 已关闭；#14 待已绑设备 Plaud 账号补跑 Live） |

```mermaid
flowchart LR
    W0["Wave 0: 文档收口提交"] --> I7["Wave 1: #7 recorder 底座"]
    W0 --> I10["Wave 1: #10 热词与 ASR 透传 (父 #6)"]

    I7 --> I8["Wave 2: #8 桌面壳原型 (父 #2, Review-gated)"]
    I7 --> I3["Wave 2: #3 Opus 压缩"]
    I7 --> I4["Wave 2: #4 Windows 双轨"]
    I8 --> I9["Wave 3: #9 双端状态栏与配置页 (父 #2, Review-gated)"]

    I10 --> I11["Wave 2: #11 LLM 稀疏校对 (父 #6)"]
    I11 --> I12["Wave 3: #12 Pull 底座与 inbox (父 #5)"]
    I12 --> I13["Wave 4: #13 安克 lark-cli (父 #5, Review-gated)"]
    I12 --> I14["Wave 4: #14 Plaud V2 (父 #5, Review-gated)"]
```

串行与并行边界说明：

- 轨道 A 共享文件：`apps/recorder/src/cli.rs`、`apps/recorder/src/main.rs`、`apps/recorder/Cargo.toml` 在 Wave 1 的 #7 定型；Wave 2 中 #3 主改编码与封装、#8 仅写 scratch 原型与 ADR、#4 主改 Windows 模块，三者文件边界分离。
- 轨道 B 共享文件：`apps/server/internal/db/migrations.go` 强制按波次串行占位，#10 占 v4（Wave 1），#11 占 v5（Wave 2），#12 占 v6（Wave 3）。
- Review-gated 集合：#8（桌面壳选型与进程架构拍板）、#9（桌面状态栏与配置页交互验收）、#13（依赖真实飞书账号确认妙记过滤规则）、#14（依赖真实 Plaud 账号确认 `.cn` 兼容性与部署形态）。
- 外部前置条件前置准备：在 Wave 1 到 Wave 3 写代码期间，同步提供 `lark-cli` 妙记 JSON 样本并确认 Plaud 区域账号，到达 Wave 4 时零等待直接开跑。

---

## 4. 各 Issue 交付清单与验收门禁

### Wave 0：规划文档收口提交（不建 Issue，已完成 `90f1b5c`）

- [x] **Depends on**：无（直接基于 `main`）。
- [x] **Files**：`AGENTS.md`、`README.md`、`apps/recorder/README.md`、`docs/architecture.md`、`docs/phase2-plan.md`。
- [x] **One change**：将已对齐的二期规划说明与本交付计划提交到 `main`，保持后续代码分支工作区干净。
- [x] **Visible result**：`git status` 干净，全仓文档对二期范围与 Issue #2 到 #14 的口径一致。
- [x] **Unit**：核对所有文档内相对路径与 Markdown 链接有效，无断链。
- [x] **Live**：执行 `git status -s` 为空且 `git diff --check` 返回 0 退出码。
- [x] **Perf**：纯文档提交无运行时指标；检查 `git diff --stat` 仅包含预期 5 个 Markdown 文件。

---

### #7：抽取 `apps/recorder` 库边界与配置持久化底座（#2 / #3 / #4 共用，Wave 1，已完成 `a3412c2`）

- [x] **Depends on**：Wave 0 文档收口提交。
- [x] **Files**：`apps/recorder/Cargo.toml`、`apps/recorder/src/lib.rs`（新增）、`apps/recorder/src/main.rs`、`apps/recorder/src/cli.rs`、`apps/recorder/src/meta.rs`。
- [x] **One change**：把采集核心模块通过 `lib.rs` 暴露为库；把 `auto_detect`、`preroll_secs`、`end_grace_secs`、`chunk_secs`、`audio_codec` 纳入 `RecorderConfig`（`config.json` `0600` 权限持久化）；新增 `ControlRequest` 配置查询与热更新 IPC 以及 `heard-recorder config get/set` 子命令。
- [x] **Visible result**：CLI 与未来桌面 UI 都能通过同一套 `RecorderConfig` 和 `control.sock` 读写连接信息与录制参数，不再把常用选项锁死在 `daemon` 启动参数里。
- [x] **Unit**：`cd apps/recorder && cargo test` 全绿；新增单测覆盖旧版 5 字段 `config.json` 向后兼容反序列化、非法参数拒绝、以及 IPC 配置读写。
- [x] **Live**：启动 `heard-recorder daemon`，用 `heard-recorder config set --auto-detect true --server-url http://127.0.0.1:8080` 更新配置后，验证 `heard-recorder status --json` 反映新状态且重启 daemon 后配置保持一致。
- [x] **Perf**：指标为 IPC `config_get` 往返延迟 p95 与 `daemon` 空载 RSS；探针为循环调用 100 次 `status` / `config get` 并用 `ps -o rss=` 采样；先在 `main` 测出 `status` IPC 延迟与空载 RSS 基线；失败红线为 p95 延迟超过 20 ms 或空载 RSS 较基线增长超过 5 MB。

---

### #10：个人热词表存储与 ASR 源头透传（父 Issue #6，Wave 1，已完成）

- [x] **Depends on**：Wave 0 文档收口提交（从 `main` 独立拉出，与 #7 并行）。
- [x] **Files**：`apps/server/internal/db/migrations.go`（migration v4）、`apps/server/internal/db/hotwords.go`（新增）、`apps/server/internal/provider/types.go`、`apps/server/internal/provider/openai_asr.go`、`apps/server/internal/provider/deepgram_asr.go`、`apps/server/internal/pipeline/worker.go`、`apps/server/internal/service/service.go`、`apps/server/internal/cli/cli.go`、`apps/server/internal/httpapi/server.go`。
- [x] **One change**：新增 SQLite migration v4 持久化个人热词表并提供 CLI / HTTP 增删查入口；在 `pipeline.Worker` 调云端 ASR 时自动拼装热词透传给 OpenAI `prompt` 和 Deepgram `keyterm`。
- [x] **Visible result**：维护好人名和专有名词热词后，后续转写请求自动携带词典引导，零额外 LLM 成本减少源头专有名词转错。
- [x] **Unit**：`cd apps/server && go test ./... -count=1` 全绿；单测覆盖热词去重、长度上限裁剪、OpenAI multipart `prompt` 字段编码、Deepgram query `keyterm` 编码以及未配热词时零变更。
- [x] **Live**：启动 `heard serve`，通过 CLI 添加 5 个专有名词热词，上传一段测试音频到指向本地 mock ASR 服务的流水线，验证实际收到的 HTTP 请求中精确包含这些热词且重启后热词不丢失。
- [x] **Perf**：指标为单次任务启动前读取热词表附加延迟；探针为表内写入 500 条热词后跑 `go test -bench` 测加载与格式化耗时（对照 `main` 0 ms 基线）；失败红线为 p95 延迟超过 2 ms。

---

### #8：双端桌面壳原型对比与架构定案（父 Issue #2，Wave 2，Review-gated，已完成 PR #15）

- [x] **Depends on**：#7。
- [x] **Files**：仅写入临时 scratch 原型目录与设计决策文档 `docs/desktop-gui-adr.md`（新增），不改正式生产源码。
- [x] **One change**：按 `playbooks/prototype.md` 在隔离目录构建一次性可运行原型，对比 Tauri 2 同进程内嵌 `heard-recorder` 库与独立前端走本机 IPC 两种形态（以及窗口常驻 vs 按需销毁策略），输出带实测数据的架构决策文档（最终额外纳入并批准方案 D：`longbridge/nsh` 0.9.0 纯 Rust）。
- [x] **Visible result**：操作者可基于真实包体、空载内存、菜单栏响应和 macOS TCC 权限行为数据拍板桌面壳与进程形态，不靠猜测定方案。
- [x] **Unit**：无正式代码单测；核对原型依赖许可证清单全部属于 MIT / Apache-2.0 / BSD。
- [x] **Live**：在 macOS 本机运行原型 `.app` 包，完成菜单栏弹窗打开与关闭、配置页渲染、触发一次模拟 TCC 权限检查，并附截图与终端日志交操作者审阅。
- [x] **Perf**：指标为关闭配置窗口仅保留菜单栏托盘时的空载 RSS 与 `.app` 包体积；探针为在 macOS 启动原型后静置 30 秒执行 `ps -o rss=` 与 `du -sh`（对照 trunk 纯命令 `heard-recorder daemon` 空载 RSS 基线）；失败红线为托盘常驻空载 RSS 超过 120 MB 或无法给出实测数据。
- [x] **Review gate**：操作者已批准方案 D（`longbridge/nsh` 0.9.0 纯 Rust），解锁 #9。

---

### #3：双轨音频 Opus 编码压缩（Wave 2，已完成 PR #18）

- [x] **Depends on**：#7。
- [x] **Files**：`apps/recorder/Cargo.toml`、`apps/recorder/Cargo.lock`、`apps/recorder/src/encoder.rs`（新增，纯 BSD-3-Clause `opus-pure` + Ogg 封装）、`apps/recorder/src/chunker.rs`、`apps/recorder/src/outbox.rs`、`apps/recorder/src/uploader.rs`、`apps/recorder/src/meta.rs`；服务端补充 `apps/server/internal/pipeline/audio_test.go` 与 `apps/server/internal/ingest/ingest_test.go`。
- [x] **One change**：增加 48 kbps 立体声 Ogg Opus 编码路径（默认保留无损 WAV，可通过 `audio_codec` 切换为 `ogg_opus`），在封存进 `outbox/` 时后台异步流式编码生成 `audio.ogg` 与匹配 `contracts/ingest-meta.schema.json` 的 `meta.json`（`codec: "ogg_opus"`），保持 60 秒防断电切片与崩溃恢复语义不变。
- [x] **Visible result**：1 小时双轨会议从约 690 MB 压至约 20 MB 上传至 `apps/server`，服务端可正常拆双轨转写并在 Web 管理台播放。
- [x] **Unit**：`cd apps/recorder && cargo test` 与 `cd apps/server && go test ./... -count=1` 全绿；新增单测验证模拟 SIGKILL 崩溃恢复后仍能正确封存 `.ogg`、SHA-256 一致，且宽带双轨人声样本拆轨后对侧串音低于目标隔离阈值。
- [x] **Live**：用真实双轨人声夹具跑完 `heard-recorder` 切片封存、流式上传到本机 `apps/server`、`ffmpeg` 拆出 `left.wav`/`right.wav`、以及在真实浏览器打开 Web 管理台 `<audio>` 播放与拖拽 Range 定位；通过谓词为拆轨后左右声道人声不串道、HTTP 206 播放正常、转写产出 `[我]` 与 `spk_0` 两条轨道。
- [x] **Perf**：指标为 10 分钟双轨音频的封装产物字节数、封存转码耗时与峰值 RSS；探针为对同一段 10 分钟 48 kHz 立体声 WAV 跑 WAV 封存（trunk 基线约 115 MB）与 Ogg Opus 封存；失败红线为产物体积大于基线的 6%（超过 7 MB）、封存实时倍率慢于 5x（耗时超 120 秒）或峰值 RSS 超过 100 MB。

---

### #4：Windows 双轨内录与通信流自动降级（Wave 2，已完成 PR #16；待 Windows 真机实测）

- [x] **Depends on**：#7（可与 #3、#8、#11 并行）。
- [x] **Files**：`apps/recorder/Cargo.toml`、`apps/recorder/src/capture/mod.rs`、`apps/recorder/src/capture/windows_wasapi.rs`（新增）、`apps/recorder/src/capture/windows_fallback.rs`（新增）、`apps/recorder/src/detect/mod.rs`、`apps/recorder/src/detect/windows_procs.rs`（新增）、`apps/recorder/src/cli.rs`（补 Windows Named Pipe 控制面）、`apps/recorder/src/main.rs`。
- [x] **One change**：基于 `wasapi` 实现 WASAPI Process Loopback 主采集与 `AudioCategory_Communications` 静音自动降级设备级 Loopback、5 秒极端冲突告警、严禁 `AUTOCONVERTPCM` 的本地麦采集、`pu64QPCPosition` 时钟对齐、`IAudioSessionManager2` 会议进程感知及 Windows 控制面。
- [x] **Visible result**：Windows 10 22H2 / Windows 11 上免驱、免管理员、零弹窗产出与 macOS 相同契约的 `desktop_windows` 双轨录音并上传到 `apps/server`。
- [x] **Unit**：Windows 交叉编译检查与 macOS `cargo test` 全绿；单测已覆盖降级状态机、5 秒极端冲突告警、Named Pipe 控录逻辑与 `pu64QPCPosition` 对齐。
- [ ] **Live**（需 Windows 真机或虚拟机，待实机补齐）：在 Win10 22H2 / Win11 戴蓝牙耳机运行一次普通会议（验证 Process Loopback 正常录到双方人声）与一次 New Teams 桌面端通话（验证触发自动降级录到对方人声，无 `-82 dB` 麦衰减），并上传本机或远端 `apps/server` 拆轨成功。
- [ ] **Perf**（需 Windows 真机，待实机补齐）：指标为 30 分钟连续录制的音频回调丢帧数、双轨时间漂移（ms）与进程 RSS；探针为 30 分钟连续双轨测试并分析首尾同步偏移；先在 macOS 记录同规格 0 丢帧参考线，Windows 失败红线为回调丢帧大于 0、30 分钟漂移超过 50 ms 或 RSS 超过 100 MB。

---

### #11：LLM 稀疏词级 Patch 错字校对与双层存储（父 Issue #6，Wave 2，已完成）

- [x] **Depends on**：#10（顺序占 migration v5）。
- [x] **Files**：`apps/server/internal/db/migrations.go`（migration v5：`transcript_segments.corrected_text`、`audio_assets.correction_done` 及更新 FTS5 触发器）、`apps/server/internal/db/pipeline.go`、`apps/server/internal/config/config.go`、`apps/server/internal/provider/types.go`、`apps/server/internal/provider/openai_llm.go`、`apps/server/internal/pipeline/correct.go`（新增纯函数补丁校验与应用）、`apps/server/internal/pipeline/worker.go`、`apps/server/internal/service/service.go`。
- [x] **One change**：在 `transcribing` 与 `chunking` 之间增加可开关的 `correcting` 阶段，按 30 到 50 句窗口并发调用轻量 LLM 只返回稀疏词级替换 `{"edits": [{"seq", "from", "to"}]}`；程序严格校验 `from` 精确匹配原句后写入 `corrected_text`（永不修改原始 `text`），并让 FTS5、语义切块与纪要总结消费有效校对稿；保留断点 `correction_done` 防重试重复扣费。
- [x] **Visible result**：错字在搜索、切块和纪要中被修正，原话与时间戳保持完好，且没出错的句子不消耗输出 Token。
- [x] **Unit**：`cd apps/server && go test ./... -count=1` 全绿；纯函数单测覆盖合法词级替换、多处替换、幻觉 `from` 不匹配自动丢弃、整句大改拒收、FTS5 搜索命中校对后新词、以及 `correction_done=1` 重试跳过校对。
- [x] **Live**：用含 5 处典型同音错字的模拟 40 句逐字稿跑通端到端流水线（本地 mock LLM 返回稀疏 Patch），验证 `heard search` 能搜到纠正后的专有名词、`get_transcript_page` 返回校对稿且数据库原始 `text` 一字未改。
- [x] **Perf**：指标为 500 句（约 1 小时会议规模）纯函数补丁应用耗时与稀疏模式相对全文重写的输出 Token 比例；探针为对 500 句含 40 处错字的夹具执行基准测试（对照 `main` 流水线 `chunking` 耗时基线）；失败红线为本地补丁校验应用超过 10 ms、或 40 处错字的 Patch JSON 字符数超过原逐字稿字符数的 15%。

---

### #9：双端状态栏 / 托盘与简易配置界面实现（父 Issue #2，Wave 3，Review-gated，已完成 PR #19；Windows 真机待实测）

- [x] **Depends on**：#7、#8（操作者批准后）。
- [x] **Files**：新建桌面壳目录 `apps/desktop/` 及 macOS / Windows 打包脚本；同步在 `apps/recorder` 抽取可复用 `RecorderRuntime` / `RecorderRuntimeHandle`，不向桌面端引入转写、LLM、数据库或搜索逻辑。
- [x] **One change**：落地 macOS 菜单栏与 Windows 系统托盘入口、录制状态与活跃会议展示、一键手动启停（含可选 `title_hint` / `tags`）、`outbox` 队列查看与手动 flush、简易配置页（服务地址、Token、保留副本、自动检测、预录、切片、黑名单与折叠高级项）以及 macOS 权限引导 / Windows 告警承接。
- [x] **Visible result**：用户在 macOS 菜单栏点击即可完成服务配置、开关自动检测、启停录制与查看上传队列，不再依赖终端命令。
- [x] **Unit**：`cd apps/desktop && cargo clippy / cargo test`、Windows 交叉编译检查与 `cd apps/recorder && cargo test` 全部通过。
- [x] **Live**：macOS 打包 `Heard.app` 已走完配置保存回显、手动启停录制、上传入库与紫灯熄灭验收（Windows 便携包真机运行待实机补测）。
- [x] **Perf**：macOS 常驻 RSS、配置页冷开耗时与安装包体积已对照 #8 基线验收通过。
- [x] **Review gate**：已由操作者验收并合入 `main`（PR #19，父 Issue #2 已关闭）。

---

### #12：统一 Pull 源底座与 `inbox/` 容器时间提取（父 Issue #5，Wave 3，已完成 PR #17）

- [x] **Depends on**：#11（顺序占 migration v6）。
- [x] **Files**：`apps/server/internal/db/migrations.go`（migration v6：`pull_sync_cursors`、`audio_assets` 的外部源标识列）、`apps/server/internal/db/pullsync.go`（新增）、`apps/server/internal/pullsync/adapter.go`（新增可插拔 Pull Source 接口与调度器）、`apps/server/internal/ingest/probe.go`（提取容器 `creation_time`）、`apps/server/internal/ingest/watcher.go`（子目录来源识别与文件名时间戳解析）、`contracts/ingest-meta.schema.json`（向后兼容扩展外部源字段）。
- [x] **One change**：定义可插拔 Pull Source Adapter 契约与游标持久化；增强 `inbox/` 监听支持按 `inbox/plaud/`、`inbox/anker/` 自动打标 `offline_bean` 并优先按文件名与容器 `creation_time` 还原真实录制时间 `started_at`。
- [x] **Visible result**：后续安克与 Plaud 适配器共享同一套增量游标、退避重试与双重幂等底座；直接把录音豆导出的 MP3 / M4A 扔进 `inbox/plaud/` 也能按真实录音时间与电脑双轨准确合并。
- [x] **Unit**：`cd apps/server && go test ./... -count=1` 全绿；单测覆盖游标推进与失败不丢游标、`creation_time` 提取、文件名时间戳正则解析、以及同时间段录音豆自动降为电脑双轨 `backup`。
- [x] **Live**：用 `ffmpeg` 生成带真实 `creation_time` 的 M4A 放入 `inbox/plaud/`，同时上传同时间段电脑双轨 WAV，验证系统合并为单个 `session`、电脑双轨为 `primary`、M4A 为 `backup` 且 `started_at` 与 `creation_time` 一致（而非文件落盘 `mtime`）。
- [x] **Perf**：指标为 `inbox/` 100 个文件轮询与 `ffprobe` 元数据提取的 CPU / RSS 开销；探针为批量放入 20 个音频测 `Watcher.PollOnce` 耗时与内存（对照 `main` `Watcher` 轮询基线）；失败红线为单个音频元数据探针超时超过 5 秒或进程峰值 RSS 超过 120 MB。

---

### #13：安克 AI 录音豆 `lark-cli` 拉取适配器（父 Issue #5，Wave 4，Review-gated，已完成 PR #20）

- [x] **Depends on**：#12，以及开工前在真实飞书环境确认 `lark-cli` 妙记列表/下载命令与安克来源过滤字段（实测已授权 `lark-cli v1.0.101` 锁定 `cover == ""` + 音频流 + `<10位Unix秒>_<UUID>.<ext>` 规则与真实起始时间）。
- [x] **Files**：`apps/server/internal/pullsync/anker_lark.go`、`anker_lark_unix.go`、`anker_lark_other.go`、`anker_lark_test.go`、`apps/server/internal/config/config.go`、`apps/server/cmd/heard/main.go`。
- [x] **One change**：实现安克录音豆 Pull Source Adapter，通过外部命令调用已授权的 `lark-cli` 获取元数据与签名直链，配合纯 Go `net/http` 流式 `HEAD`/`GET`、RFC 3533 Ogg 帧完整性校验与进程组超时清理增量入箱，按 `minute_token` + SHA-256 双重去重。
- [x] **Visible result**：安克录音豆同步到飞书妙记的新录音按周期自动进入 `heard` 收件箱并还原真实录制时间 `started_at`，重复轮询零重复入库。
- [x] **Unit**：`cd apps/server && CGO_ENABLED=0 go test ./... -count=1`（14/14 包）、`go test -race`、`go vet` 与 macOS/Windows 零 CGO 构建全绿；通过双模型只读 `/interrogate`（Codex + Gemini 4 Carbon）11 项发现全部修复并补齐回归单测。
- [x] **Live**：对本机真实已授权 `lark-cli` 跑通连续两次同步：Sync #1 入箱 2 条真实安克录音（`obcnrtxba28b7263t1q4iy83` `started_at=2026-12-12T12:59:08Z`、`11,623,433` 字节 `ogg_opus`；`obcnsfnry72r466yeh825oog` `30,944,761` 字节），Sync #2 `ingested=0` 且维持 2 条会话/资产/任务无重复转写。
- [x] **Perf**：连续 5 次真实空轮询 `783ms` 到 `920ms`（均值 `830ms`，红线 `< 10s`）；30 分钟 48 kHz 立体声 WAV（`329.6 MiB`）流式拉取峰值 RSS `19.2 MiB`（红线 `< 150 MB`）。
- [x] **Review gate**：已由操作者确认过滤规则与起始时间并批准合入 `main`（PR #20）。

---

### #14：Plaud 官方 `@plaud-ai/cli` / MCP V2 拉取适配器（父 Issue #5，Wave 4，Review-gated，已完成 PR #21；待已绑硬件账号补跑 Live）

- [x] **Depends on**：#12（与 #13 并行），已在临时目录拆包实证 `@plaud-ai/cli@0.3.19` 与 `@plaud-ai/mcp@0.3.18` V2 线协议并采用纯 Go `net/http` 实现（零 Node.js 运行时与零 `posthog-node` 遥测）。
- [x] **Files**：`apps/server/internal/pullsync/plaud.go`、`plaud_flock_unix.go`、`plaud_flock_other.go`、`plaud_test.go`、`apps/server/internal/config/config.go`、`apps/server/cmd/heard/main.go`、`apps/server/internal/cli/cli.go`。
- [x] **One change**：实现纯 Go Plaud V2 Pull Source Adapter 与 `heard plaud import-token|status|sync` 命令，覆盖 Plaud 4.0 Identity OAuth2 与 Legacy Portal 链路、`get_changes` 游标与 `INVALID_CURSOR` 恢复、`501 UNSUPPORTED` 回退 `list_recordings`、24 小时临时链接防降级/防 SSRF 流式下载（512 MiB 上限）与 `0600` + `flock` 并发安全令牌刷新。
- [x] **Visible result**：开启 PCS 的 Plaud 账号完成一次桌面 `npx @plaud-ai/cli@latest login` 并 `heard plaud import-token` 后即可纯 Go 定时增量入箱，零 Cloudflare WAF 拦截、零 Node.js 镜像膨胀。
- [x] **Unit**：`cd apps/server && CGO_ENABLED=0 go test ./... -count=1`（14/14 包）、`go test -race`、`go vet` 与跨平台零 CGO 构建全绿；通过双模型只读 `/interrogate`（Codex + Gemini 4 Carbon）全部 13 组根因修复并补齐回归单测。
- [ ] **Live**（待已绑定 Plaud 硬件的账号补跑）：实测注册国际版 `plaud.ai` 空账号登录需先绑定硬件设备；待有激活账号后执行 `npx @plaud-ai/cli@latest login` -> `heard plaud import-token` -> 连续两次 `heard plaud sync` 验证真接口入箱与幂等。
- [x] **Perf**：64 MiB WAV 流式拉取耗时 `73.3ms`、`HeapInuse = 1.86 MB`（红线 `< 150 MB`），连续 5 次空轮询均值 `263.6µs`，主 Go 镜像因零 Node.js 依赖增量为 `0 MB`。
- [x] **Review gate**：已由操作者批准合入 `main`（PR #21，父 Issue #5 已关闭）。

---

## 5. 剩余推进入口

Wave 0 ~ Wave 4 全部 10 个开发 Issue 已收口至 `main`（`b642a67`），三个父 Issue（#2、#5、#6）均已关闭。后续仅需在外部硬件条件就绪时补跑：Windows 真机补测 #4 与 #9 的 Live / Perf，以及绑定 Plaud 硬件账号后补跑 #14 的 Live 联调。
