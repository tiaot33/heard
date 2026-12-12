use crate::detect::{AudioProcessSnapshot, AttributionSource};
use std::collections::{BTreeMap, HashMap, HashSet};
use std::fmt;
use std::time::{Duration, Instant};

pub const DEFAULT_TRIGGER_THRESHOLD: u32 = 65;
pub const SCORE_DEDICATED_APP: u32 = 40;
pub const SCORE_ACTIVE_OUTPUT: u32 = 30;
pub const SCORE_ACTIVE_MIC: u32 = 25;
pub const SCORE_CALL_HFP_SIGNAL: u32 = 5;
pub const SCORE_BROWSER_DUPLEX_SUSTAINED: u32 = 10;

pub const DEFAULT_WECHAT_MIC_HOLD: Duration = Duration::from_secs(5);
pub const DEFAULT_BROWSER_MIC_HOLD: Duration = Duration::from_secs(3);
pub const DEFAULT_END_GRACE_PERIOD: Duration = Duration::from_secs(15);

pub const DEFAULT_ENTERTAINMENT_BLACKLIST: &[&str] = &[
    // macOS bundle IDs
    "com.apple.music",
    "com.spotify.client",
    "com.tencent.qqmusicmac",
    "com.netease.163music",
    "com.kugou.mac",
    "cn.kuwo.kuwomusic",
    "com.apple.tv",
    "org.videolan.vlc",
    "com.colliderli.iina",
    "com.apple.quicktimeplayerx",
    "tv.danmaku.bili",
    "com.bilibili.bilibili",
    "com.apple.podcasts",
    "com.audirvana.audirvana-studio",
    "com.audirvana.audirvana-origin",
    "com.audirvana.audirvana",
    "com.tidal.desktop",
    // Windows executables
    "spotify.exe",
    "qqmusic.exe",
    "cloudmusic.exe",
    "kugou.exe",
    "kwmusic.exe",
    "vlc.exe",
    "potplayermini64.exe",
    "potplayermini.exe",
    "mpc-hc64.exe",
    "mpc-be64.exe",
    "bilibili.exe",
    "applemusic.exe",
    "itunes.exe",
    "foobar2000.exe",
    "musicbee.exe",
    "tidal.exe",
    "microsoft.media.player.exe",
    "wmplayer.exe",
];

#[derive(Debug, Clone)]
pub struct BlacklistConfig {
    bundle_ids: HashSet<String>,
}

impl Default for BlacklistConfig {
    fn default() -> Self {
        Self::new(true, std::iter::empty::<String>())
    }
}

impl BlacklistConfig {
    pub fn new(include_defaults: bool, extra_bundle_ids: impl IntoIterator<Item = String>) -> Self {
        let mut bundle_ids = HashSet::new();
        if include_defaults {
            for &id in DEFAULT_ENTERTAINMENT_BLACKLIST {
                bundle_ids.insert(id.to_owned());
            }
        }
        for id in extra_bundle_ids {
            let norm = normalize_process_identifier(&id);
            if !norm.is_empty() {
                bundle_ids.insert(norm);
            }
        }
        Self { bundle_ids }
    }

    pub fn is_blacklisted(&self, bundle_id: &str) -> bool {
        let norm = normalize_process_identifier(bundle_id);
        if norm.is_empty() {
            return false;
        }
        if self.bundle_ids.contains(&norm) {
            return true;
        }
        let stripped = strip_helper_suffixes(&norm);
        if stripped != norm && self.bundle_ids.contains(stripped) {
            return true;
        }
        self.bundle_ids
            .iter()
            .any(|entry| matches_bundle_or_child(&norm, entry))
    }

    pub fn is_snapshot_blacklisted(&self, snap: &AudioProcessSnapshot) -> bool {
        self.is_blacklisted(&snap.attributed.bundle_id)
            || snap
                .raw_bundle_id
                .as_deref()
                .is_some_and(|raw| self.is_blacklisted(raw))
            || self.is_blacklisted(&snap.attributed.app_name)
    }

    pub fn excluded_audio_object_ids(&self, snapshots: &[AudioProcessSnapshot]) -> Vec<u32> {
        let mut ids: Vec<u32> = snapshots
            .iter()
            .filter(|snap| snap.audio_object_id != 0 && (snap.is_self || self.is_snapshot_blacklisted(snap)))
            .map(|snap| snap.audio_object_id)
            .collect();
        ids.sort_unstable();
        ids.dedup();
        ids
    }

    pub fn excluded_pids(&self, snapshots: &[AudioProcessSnapshot]) -> Vec<u32> {
        let mut pids: Vec<u32> = snapshots
            .iter()
            .filter(|snap| snap.pid > 0 && (snap.is_self || self.is_snapshot_blacklisted(snap)))
            .map(|snap| snap.pid as u32)
            .collect();
        pids.sort_unstable();
        pids.dedup();
        pids
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum MeetingAppId {
    TencentMeeting,
    Feishu,
    DingTalk,
    WeCom,
    WeChat,
    Zoom,
    Teams,
    Slack,
    FaceTime,
    Browser,
}

impl MeetingAppId {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::TencentMeeting => "tencent_meeting",
            Self::Feishu => "feishu",
            Self::DingTalk => "dingtalk",
            Self::WeCom => "wecom",
            Self::WeChat => "wechat",
            Self::Zoom => "zoom",
            Self::Teams => "teams",
            Self::Slack => "slack",
            Self::FaceTime => "facetime",
            Self::Browser => "browser",
        }
    }

    pub fn category(self) -> MeetingAppCategory {
        match self {
            Self::WeChat => MeetingAppCategory::HybridWeChat,
            Self::Browser => MeetingAppCategory::Browser,
            Self::TencentMeeting
            | Self::Feishu
            | Self::DingTalk
            | Self::WeCom
            | Self::Zoom
            | Self::Teams
            | Self::Slack
            | Self::FaceTime => MeetingAppCategory::Dedicated,
        }
    }
}

impl fmt::Display for MeetingAppId {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum MeetingAppCategory {
    Dedicated,
    HybridWeChat,
    Browser,
}

const BROWSER_BASE_BUNDLE_IDS: &[&str] = &[
    "com.google.chrome",
    "com.microsoft.edgemac",
    "company.thebrowser.browser",
    "com.apple.safari",
    "com.brave.browser",
    "org.mozilla.firefox",
    // Windows browser executables
    "chrome.exe",
    "msedge.exe",
    "firefox.exe",
    "brave.exe",
    "arc.exe",
    "vivaldi.exe",
    "opera.exe",
];

pub fn normalize_bundle_id(bundle_id: &str) -> String {
    bundle_id.trim().to_ascii_lowercase()
}

pub fn normalize_process_identifier(raw: &str) -> String {
    let trimmed = raw.trim();
    let base = if trimmed.contains('\\') || trimmed.contains('/') {
        trimmed.rsplit(['\\', '/']).next().unwrap_or(trimmed).trim()
    } else {
        trimmed
    };
    base.to_ascii_lowercase()
}

const WINDOWS_GENERIC_WEBVIEW_HOSTS: &[&str] = &["msedgewebview2.exe", "webviewhost.exe"];

const WINDOWS_SHELL_BOUNDARIES: &[&str] = &[
    "explorer.exe",
    "svchost.exe",
    "services.exe",
    "cmd.exe",
    "powershell.exe",
    "pwsh.exe",
    "conhost.exe",
    "wininit.exe",
    "winlogon.exe",
    "runtimebroker.exe",
    "sihost.exe",
];

pub fn is_generic_windows_webview_host(exe_name: &str) -> bool {
    let norm = normalize_process_identifier(exe_name);
    WINDOWS_GENERIC_WEBVIEW_HOSTS.contains(&norm.as_str())
}

pub fn is_windows_shell_boundary(exe_name: &str) -> bool {
    let norm = normalize_process_identifier(exe_name);
    WINDOWS_SHELL_BOUNDARIES.contains(&norm.as_str())
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WindowsProcNode {
    pub parent_pid: u32,
    pub exe_name: String,
    pub creation_time: Option<u64>,
}

/// Resolves the attributed root `(pid, exe_name, AttributionSource)` for a Windows audio process.
///
/// - Normally climbs parent links ONLY while parent has the same case-insensitive executable name
///   (same-image-name capping so we never climb into `explorer.exe`).
/// - For generic embedded WebView hosts (`msedgewebview2.exe`, `webviewhost.exe`), allows climbing
///   into a non-shell host parent (e.g. `ms-teams.exe` or `DingTalk.exe`) and then continues
///   same-image-name capping on that host.
/// - Guards against PID reuse by refusing to climb if `parent.creation_time > child.creation_time`.
pub fn resolve_windows_parent_attribution(
    pid: u32,
    exe_name: &str,
    table: &HashMap<u32, WindowsProcNode>,
) -> (u32, String, AttributionSource) {
    const MAX_HOPS: usize = 12;

    let mut current_pid = pid;
    let mut current_exe = exe_name.to_owned();
    let mut current_created = table.get(&pid).and_then(|n| n.creation_time);
    let mut climbed = false;

    for _ in 0..MAX_HOPS {
        let Some(entry) = table.get(&current_pid) else {
            break;
        };
        let parent_pid = entry.parent_pid;
        if parent_pid == 0 || parent_pid == current_pid {
            break;
        }
        let Some(parent_entry) = table.get(&parent_pid) else {
            break;
        };
        if let (Some(child_ct), Some(parent_ct)) = (current_created, parent_entry.creation_time)
            && parent_ct > child_ct
        {
            break;
        }

        let same_image = parent_entry.exe_name.eq_ignore_ascii_case(&current_exe);
        let webview_to_host = is_generic_windows_webview_host(&current_exe)
            && !is_windows_shell_boundary(&parent_entry.exe_name)
            && !parent_entry.exe_name.is_empty();

        if !same_image && !webview_to_host {
            break;
        }

        current_pid = parent_pid;
        current_exe = parent_entry.exe_name.clone();
        if let Some(parent_ct) = parent_entry.creation_time {
            current_created = Some(parent_ct);
        }
        climbed = true;
    }

    let source = if climbed {
        AttributionSource::ParentProcessChain
    } else {
        AttributionSource::ProcessNameFallback
    };
    (current_pid, current_exe, source)
}

pub fn strip_helper_suffixes(bundle_id: &str) -> &str {
    const SUFFIXES: &[&str] = &[
        ".renderer",
        ".gpu",
        ".plugin",
        ".alerts",
        ".audio",
        ".utility",
        ".network",
        ".extension",
        ".helper",
        "-helper",
    ];
    let mut current = bundle_id.trim();
    loop {
        let mut stripped = false;
        for &suffix in SUFFIXES {
            if current.len() > suffix.len()
                && current.as_bytes()[current.len() - suffix.len()..]
                    .eq_ignore_ascii_case(suffix.as_bytes())
            {
                let candidate = &current[..current.len() - suffix.len()];
                if candidate.contains('.') {
                    current = candidate;
                    stripped = true;
                    break;
                }
            }
        }
        if !stripped {
            break;
        }
    }
    current
}

fn matches_bundle_or_child(norm: &str, base: &str) -> bool {
    norm == base
        || norm
            .strip_prefix(base)
            .is_some_and(|rest| rest.starts_with('.'))
}

fn matches_any_base(norm: &str, stripped: &str, bases: &[&str]) -> bool {
    bases
        .iter()
        .any(|&base| matches_bundle_or_child(norm, base) || matches_bundle_or_child(stripped, base))
}

pub fn classify_meeting_app(bundle_id: &str) -> Option<MeetingAppId> {
    let norm = normalize_process_identifier(bundle_id);
    if norm.is_empty() {
        return None;
    }
    let stripped = strip_helper_suffixes(&norm);

    if matches_any_base(
        &norm,
        stripped,
        &[
            "com.tencent.meeting",
            "com.tencent.tencentmeeting",
            "com.tencent.wemeet",
            "wemeetapp.exe",
            "voovmeetingapp.exe",
            "wemeetservice.exe",
        ],
    ) {
        return Some(MeetingAppId::TencentMeeting);
    }

    if matches_any_base(
        &norm,
        stripped,
        &[
            "com.electron.lark",
            "com.bytedance.macos.feishu",
            "com.larksuite.larkapp",
            "feishu.exe",
            "lark.exe",
        ],
    ) {
        return Some(MeetingAppId::Feishu);
    }

    if matches_any_base(
        &norm,
        stripped,
        &[
            "com.alibaba.dingtalkmac",
            "com.alibaba.dingtalk-helper",
            "com.dingtalk.mac",
            "dingtalk.exe",
        ],
    ) {
        return Some(MeetingAppId::DingTalk);
    }

    if matches_any_base(
        &norm,
        stripped,
        &["com.tencent.weworkmac", "wxwork.exe", "wxworkweb.exe"],
    ) {
        return Some(MeetingAppId::WeCom);
    }

    if matches_any_base(
        &norm,
        stripped,
        &[
            "com.tencent.xinwechat",
            "wechat.exe",
            "weixin.exe",
            "wechatappex.exe",
        ],
    ) {
        return Some(MeetingAppId::WeChat);
    }

    if matches_any_base(
        &norm,
        stripped,
        &[
            "us.zoom.xos",
            "us.zoom.cpthost",
            "us.zoom.zoomphone",
            "us.zoom.aomhost",
            "us.zoom.caphost",
            "zoom.exe",
            "cpthost.exe",
            "zoomhybridconf.exe",
            "zoomwebviewhost.exe",
        ],
    ) {
        return Some(MeetingAppId::Zoom);
    }

    if matches_any_base(
        &norm,
        stripped,
        &[
            "com.microsoft.teams2",
            "com.microsoft.teams",
            "ms-teams.exe",
            "ms-teams_modulehost.exe",
            "teams.exe",
        ],
    ) || norm.starts_with("msteams_")
    {
        return Some(MeetingAppId::Teams);
    }

    if matches_any_base(&norm, stripped, &["com.tinyspeck.slackmacgap", "slack.exe"]) {
        return Some(MeetingAppId::Slack);
    }

    if matches_any_base(
        &norm,
        stripped,
        &[
            "com.apple.facetime",
            "callservicesd",
            "avconferenced",
            "com.apple.callservicesd",
            "com.apple.avconferenced",
            "com.apple.telephonyutilities",
        ],
    ) {
        return Some(MeetingAppId::FaceTime);
    }

    if matches_any_base(&norm, stripped, BROWSER_BASE_BUNDLE_IDS) {
        return Some(MeetingAppId::Browser);
    }

    None
}

fn canonical_browser_family(snap: &AudioProcessSnapshot) -> String {
    for candidate in [
        Some(snap.attributed.bundle_id.as_str()),
        snap.raw_bundle_id.as_deref(),
        Some(snap.attributed.app_name.as_str()),
    ]
    .into_iter()
    .flatten()
    {
        let norm = normalize_process_identifier(candidate);
        let stripped = strip_helper_suffixes(&norm);
        for &base in BROWSER_BASE_BUNDLE_IDS {
            if matches_bundle_or_child(&norm, base) || matches_bundle_or_child(stripped, base) {
                return base.to_owned();
            }
        }
    }
    let norm = normalize_process_identifier(&snap.attributed.bundle_id);
    strip_helper_suffixes(&norm).to_owned()
}

pub fn classify_snapshot(snap: &AudioProcessSnapshot) -> Option<MeetingAppId> {
    classify_meeting_app(&snap.attributed.bundle_id)
        .or_else(|| snap.raw_bundle_id.as_deref().and_then(classify_meeting_app))
        .or_else(|| classify_meeting_app(&snap.attributed.app_name))
}

#[derive(Debug, Clone, Copy)]
pub struct DetectorConfig {
    pub trigger_threshold: u32,
    pub wechat_mic_hold: Duration,
    pub browser_mic_hold: Duration,
    pub end_grace_period: Duration,
}

impl Default for DetectorConfig {
    fn default() -> Self {
        Self {
            trigger_threshold: DEFAULT_TRIGGER_THRESHOLD,
            wechat_mic_hold: DEFAULT_WECHAT_MIC_HOLD,
            browser_mic_hold: DEFAULT_BROWSER_MIC_HOLD,
            end_grace_period: DEFAULT_END_GRACE_PERIOD,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AppScoreBreakdown {
    pub app_id: MeetingAppId,
    pub bundle_id: String,
    pub app_name: String,
    pub score: u32,
    pub has_output: bool,
    pub has_mic: bool,
    pub sustained_mic_ms: u64,
    pub triggers: bool,
    pub pending_hold: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MeetingDetectionState {
    Idle,
    PendingHold {
        app_id: MeetingAppId,
        bundle_id: String,
        app_name: String,
        score: u32,
        held_for: Duration,
    },
    InMeeting {
        app_id: MeetingAppId,
        bundle_id: String,
        app_name: String,
        score: u32,
    },
    EndingGrace {
        app_id: MeetingAppId,
        bundle_id: String,
        app_name: String,
        silent_for: Duration,
    },
}

impl fmt::Display for MeetingDetectionState {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Idle => f.write_str("idle"),
            Self::PendingHold {
                app_id,
                score,
                held_for,
                ..
            } => write!(
                f,
                "pending_hold(app={app_id}, score={score}, held={:.1}s)",
                held_for.as_secs_f64()
            ),
            Self::InMeeting { app_id, score, .. } => {
                write!(f, "in_meeting(app={app_id}, score={score})")
            }
            Self::EndingGrace {
                app_id, silent_for, ..
            } => write!(
                f,
                "ending_grace(app={app_id}, silent={:.1}s)",
                silent_for.as_secs_f64()
            ),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MeetingEvent {
    MeetingStarted {
        app_id: MeetingAppId,
        bundle_id: String,
        app_name: String,
        score: u32,
    },
    MeetingEnded {
        app_id: MeetingAppId,
        bundle_id: String,
        app_name: String,
    },
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MeetingEvaluation {
    pub state: MeetingDetectionState,
    pub event: Option<MeetingEvent>,
    pub candidates: Vec<AppScoreBreakdown>,
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash)]
enum GroupKey {
    App(MeetingAppId),
    Browser(String),
}

#[derive(Debug, Clone)]
struct ActiveMeeting {
    group_key: GroupKey,
    app_id: MeetingAppId,
    bundle_id: String,
    app_name: String,
    last_score: u32,
    silent_since: Option<Instant>,
}

struct GroupedApp {
    app_id: MeetingAppId,
    bundle_id: String,
    app_name: String,
    rep_rank: (u8, u8, u8),
    has_output: bool,
    has_mic: bool,
}

struct EvaluatedCandidate {
    group_key: GroupKey,
    breakdown: AppScoreBreakdown,
    keeps_same_app_alive: bool,
}

fn representative_rank(app_id: MeetingAppId, snap: &AudioProcessSnapshot) -> (u8, u8, u8) {
    let source_rank = match snap.attributed.attribution_source {
        AttributionSource::OutermostAppBundle => 0,
        AttributionSource::ResponsibilityXpc => 1,
        AttributionSource::ParentProcessChain => 2,
        AttributionSource::CoreAudioBundleId => 3,
        AttributionSource::ProcessNameFallback => 4,
    };
    let norm = normalize_process_identifier(&snap.attributed.bundle_id);
    let primary_rank = match app_id {
        MeetingAppId::FaceTime => match norm.as_str() {
            "com.apple.facetime" => 0,
            "com.apple.telephonyutilities" | "callservicesd" | "com.apple.callservicesd" => 1,
            _ => 2,
        },
        MeetingAppId::Zoom => {
            if norm == "us.zoom.xos" || norm == "zoom.exe" {
                0
            } else {
                1
            }
        }
        MeetingAppId::TencentMeeting => {
            if matches!(
                norm.as_str(),
                "com.tencent.meeting"
                    | "com.tencent.tencentmeeting"
                    | "wemeetapp.exe"
                    | "voovmeetingapp.exe"
            ) {
                0
            } else {
                1
            }
        }
        MeetingAppId::DingTalk => {
            if norm == "com.alibaba.dingtalkmac" || norm == "dingtalk.exe" {
                0
            } else {
                1
            }
        }
        MeetingAppId::Teams => {
            if matches!(
                norm.as_str(),
                "com.microsoft.teams2" | "com.microsoft.teams" | "ms-teams.exe" | "teams.exe"
            ) {
                0
            } else {
                1
            }
        }
        MeetingAppId::WeCom => {
            if norm == "com.tencent.weworkmac" || norm == "wxwork.exe" {
                0
            } else {
                1
            }
        }
        MeetingAppId::WeChat => {
            if matches!(
                norm.as_str(),
                "com.tencent.xinwechat" | "wechat.exe" | "weixin.exe"
            ) {
                0
            } else {
                1
            }
        }
        _ => 0,
    };
    let active_rank = if snap.is_running_input || snap.is_running_output {
        0
    } else {
        1
    };
    (primary_rank, source_rank, active_rank)
}

pub struct MeetingDetector {
    config: DetectorConfig,
    sustained_since: HashMap<GroupKey, Instant>,
    active_meeting: Option<ActiveMeeting>,
}

impl Default for MeetingDetector {
    fn default() -> Self {
        Self::new(DetectorConfig::default())
    }
}

impl MeetingDetector {
    pub fn new(config: DetectorConfig) -> Self {
        Self {
            config,
            sustained_since: HashMap::new(),
            active_meeting: None,
        }
    }

    pub fn set_end_grace_period(&mut self, end_grace_period: Duration) {
        self.config.end_grace_period = end_grace_period;
    }

    pub fn reset(&mut self) {
        self.sustained_since.clear();
        self.active_meeting = None;
    }

    pub fn evaluate(
        &mut self,
        now: Instant,
        snapshots: &[AudioProcessSnapshot],
        bluetooth_hfp_active: bool,
    ) -> MeetingEvaluation {
        let mut grouped: BTreeMap<GroupKey, GroupedApp> = BTreeMap::new();
        for snap in snapshots {
            if snap.is_self {
                continue;
            }
            let Some(app_id) = classify_snapshot(snap) else {
                continue;
            };
            let key = match app_id {
                MeetingAppId::Browser => GroupKey::Browser(canonical_browser_family(snap)),
                other => GroupKey::App(other),
            };
            let rank = representative_rank(app_id, snap);
            let entry = grouped.entry(key).or_insert_with(|| GroupedApp {
                app_id,
                bundle_id: snap.attributed.bundle_id.clone(),
                app_name: snap.attributed.app_name.clone(),
                rep_rank: rank,
                has_output: false,
                has_mic: false,
            });
            if rank < entry.rep_rank {
                entry.bundle_id = snap.attributed.bundle_id.clone();
                entry.app_name = snap.attributed.app_name.clone();
                entry.rep_rank = rank;
            }
            entry.has_output |= snap.is_running_output;
            entry.has_mic |= snap.is_running_input;
        }

        self.sustained_since.retain(|k, _| grouped.contains_key(k));

        let mut evaluated = Vec::with_capacity(grouped.len());

        for (key, group) in grouped {
            let category = group.app_id.category();
            let hold_condition = match category {
                MeetingAppCategory::Dedicated => group.has_mic,
                MeetingAppCategory::HybridWeChat => group.has_mic,
                MeetingAppCategory::Browser => group.has_mic && group.has_output,
            };

            let held_for = if hold_condition {
                let since = *self.sustained_since.entry(key.clone()).or_insert(now);
                now.saturating_duration_since(since)
            } else {
                self.sustained_since.remove(&key);
                Duration::ZERO
            };

            let (score, triggers, pending_hold, keeps_same_app_alive) = match category {
                MeetingAppCategory::Dedicated => {
                    let mut s = SCORE_DEDICATED_APP;
                    if group.has_output {
                        s += SCORE_ACTIVE_OUTPUT;
                    }
                    if group.has_mic {
                        s += SCORE_ACTIVE_MIC;
                    }
                    if bluetooth_hfp_active {
                        s += SCORE_CALL_HFP_SIGNAL;
                    }
                    let active = group.has_output || group.has_mic;
                    (s, s >= self.config.trigger_threshold, false, active)
                }
                MeetingAppCategory::HybridWeChat => {
                    let mut s = SCORE_DEDICATED_APP;
                    if group.has_output {
                        s += SCORE_ACTIVE_OUTPUT;
                    }
                    if group.has_mic {
                        s += SCORE_ACTIVE_MIC;
                    }
                    if bluetooth_hfp_active {
                        s += SCORE_CALL_HFP_SIGNAL;
                    }
                    let duplex = group.has_mic && group.has_output;
                    let hold_met = group.has_mic && held_for >= self.config.wechat_mic_hold;
                    let triggers = duplex && hold_met && s >= self.config.trigger_threshold;
                    let pending = duplex && !hold_met && s >= self.config.trigger_threshold;
                    (s, triggers, pending, duplex)
                }
                MeetingAppCategory::Browser => {
                    let mut s = 0u32;
                    if group.has_output {
                        s += SCORE_ACTIVE_OUTPUT;
                    }
                    if group.has_mic {
                        s += SCORE_ACTIVE_MIC;
                    }
                    if bluetooth_hfp_active {
                        s += SCORE_CALL_HFP_SIGNAL;
                    }
                    let duplex = group.has_mic && group.has_output;
                    let hold_met = duplex && held_for >= self.config.browser_mic_hold;
                    if hold_met {
                        s += SCORE_BROWSER_DUPLEX_SUSTAINED;
                    }
                    let triggers = duplex && hold_met && s >= self.config.trigger_threshold;
                    let pending = duplex && !hold_met;
                    (s, triggers, pending, duplex)
                }
            };

            evaluated.push(EvaluatedCandidate {
                group_key: key,
                breakdown: AppScoreBreakdown {
                    app_id: group.app_id,
                    bundle_id: group.bundle_id,
                    app_name: group.app_name,
                    score,
                    has_output: group.has_output,
                    has_mic: group.has_mic,
                    sustained_mic_ms: held_for.as_millis() as u64,
                    triggers,
                    pending_hold,
                },
                keeps_same_app_alive,
            });
        }

        evaluated.sort_by(|a, b| {
            b.breakdown
                .triggers
                .cmp(&a.breakdown.triggers)
                .then_with(|| b.breakdown.score.cmp(&a.breakdown.score))
                .then_with(|| a.breakdown.bundle_id.cmp(&b.breakdown.bundle_id))
        });

        let best_trigger = evaluated.iter().find(|c| c.breakdown.triggers);
        let best_pending = evaluated.iter().find(|c| c.breakdown.pending_hold);

        let mut event = None;
        let state = match self.active_meeting.as_mut() {
            None => {
                if let Some(winner) = best_trigger {
                    self.active_meeting = Some(ActiveMeeting {
                        group_key: winner.group_key.clone(),
                        app_id: winner.breakdown.app_id,
                        bundle_id: winner.breakdown.bundle_id.clone(),
                        app_name: winner.breakdown.app_name.clone(),
                        last_score: winner.breakdown.score,
                        silent_since: None,
                    });
                    event = Some(MeetingEvent::MeetingStarted {
                        app_id: winner.breakdown.app_id,
                        bundle_id: winner.breakdown.bundle_id.clone(),
                        app_name: winner.breakdown.app_name.clone(),
                        score: winner.breakdown.score,
                    });
                    MeetingDetectionState::InMeeting {
                        app_id: winner.breakdown.app_id,
                        bundle_id: winner.breakdown.bundle_id.clone(),
                        app_name: winner.breakdown.app_name.clone(),
                        score: winner.breakdown.score,
                    }
                } else if let Some(pending) = best_pending {
                    MeetingDetectionState::PendingHold {
                        app_id: pending.breakdown.app_id,
                        bundle_id: pending.breakdown.bundle_id.clone(),
                        app_name: pending.breakdown.app_name.clone(),
                        score: pending.breakdown.score,
                        held_for: Duration::from_millis(pending.breakdown.sustained_mic_ms),
                    }
                } else {
                    MeetingDetectionState::Idle
                }
            }
            Some(active) => {
                let same_app_active = evaluated
                    .iter()
                    .find(|e| e.group_key == active.group_key && e.keeps_same_app_alive);
                let active_still_triggering = same_app_active.is_some_and(|e| e.breakdown.triggers);

                if let Some(same) = same_app_active
                    && (active_still_triggering || best_trigger.is_none())
                {
                    active.silent_since = None;
                    active.bundle_id = same.breakdown.bundle_id.clone();
                    active.app_name = same.breakdown.app_name.clone();
                    active.last_score = same.breakdown.score;
                    MeetingDetectionState::InMeeting {
                        app_id: active.app_id,
                        bundle_id: active.bundle_id.clone(),
                        app_name: active.app_name.clone(),
                        score: active.last_score,
                    }
                } else if let Some(winner) = best_trigger {
                    active.silent_since = None;
                    active.group_key = winner.group_key.clone();
                    active.app_id = winner.breakdown.app_id;
                    active.bundle_id = winner.breakdown.bundle_id.clone();
                    active.app_name = winner.breakdown.app_name.clone();
                    active.last_score = winner.breakdown.score;
                    MeetingDetectionState::InMeeting {
                        app_id: active.app_id,
                        bundle_id: active.bundle_id.clone(),
                        app_name: active.app_name.clone(),
                        score: active.last_score,
                    }
                } else {
                    let since = *active.silent_since.get_or_insert(now);
                    let silent_for = now.saturating_duration_since(since);
                    if silent_for >= self.config.end_grace_period {
                        let ended = self.active_meeting.take().expect("active meeting present");
                        event = Some(MeetingEvent::MeetingEnded {
                            app_id: ended.app_id,
                            bundle_id: ended.bundle_id,
                            app_name: ended.app_name,
                        });
                        MeetingDetectionState::Idle
                    } else {
                        MeetingDetectionState::EndingGrace {
                            app_id: active.app_id,
                            bundle_id: active.bundle_id.clone(),
                            app_name: active.app_name.clone(),
                            silent_for,
                        }
                    }
                }
            }
        };

        let candidates = evaluated.into_iter().map(|e| e.breakdown).collect();
        MeetingEvaluation {
            state,
            event,
            candidates,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::detect::{AttributedApp, AttributionSource};

    fn make_snap(
        audio_object_id: u32,
        bundle_id: &str,
        app_name: &str,
        running_in: bool,
        running_out: bool,
        is_self: bool,
    ) -> AudioProcessSnapshot {
        AudioProcessSnapshot {
            audio_object_id,
            pid: 2000 + audio_object_id as i32,
            raw_bundle_id: Some(bundle_id.to_owned()),
            attributed: AttributedApp {
                bundle_id: bundle_id.to_owned(),
                app_name: app_name.to_owned(),
                pid: 2000 + audio_object_id as i32,
                audio_object_id,
                attribution_source: AttributionSource::OutermostAppBundle,
            },
            is_running: running_in || running_out,
            is_running_input: running_in,
            is_running_output: running_out,
            is_self,
        }
    }

    #[test]
    fn blacklist_matches_defaults_custom_and_always_excludes_self() {
        let cfg = BlacklistConfig::new(true, ["com.custom.Player".to_owned()]);
        assert!(cfg.is_blacklisted("com.apple.Music"));
        assert!(cfg.is_blacklisted("com.spotify.client"));
        assert!(cfg.is_blacklisted("com.tencent.QQMusicMac"));
        assert!(cfg.is_blacklisted("com.netease.163music"));
        assert!(cfg.is_blacklisted("tv.danmaku.bili"));
        assert!(cfg.is_blacklisted("com.custom.player"));
        assert!(!cfg.is_blacklisted("com.electron.lark"));

        let snaps = vec![
            make_snap(10, "com.heard.recorder", "HeardRecorder", true, false, true),
            make_snap(20, "com.spotify.client", "Spotify", false, true, false),
            make_snap(30, "com.electron.lark", "Lark", true, true, false),
            make_snap(40, "com.custom.Player", "CustomPlayer", false, true, false),
        ];
        assert_eq!(cfg.excluded_audio_object_ids(&snaps), vec![10, 20, 40]);

        let no_defaults = BlacklistConfig::new(false, ["com.custom.Player".to_owned()]);
        assert!(!no_defaults.is_blacklisted("com.spotify.client"));
        assert_eq!(no_defaults.excluded_audio_object_ids(&snaps), vec![10, 40]);
    }

    #[test]
    fn feishu_text_chat_idle_does_not_trigger_but_active_audio_does() {
        let t0 = Instant::now();
        let mut detector = MeetingDetector::default();

        let idle_feishu = vec![make_snap(
            100,
            "com.electron.lark",
            "Feishu",
            false,
            false,
            false,
        )];
        let eval = detector.evaluate(t0, &idle_feishu, false);
        assert_eq!(eval.state, MeetingDetectionState::Idle);
        assert_eq!(eval.event, None);
        assert_eq!(eval.candidates[0].score, 40);
        assert!(!eval.candidates[0].triggers);

        let active_output = vec![make_snap(
            100,
            "com.electron.lark",
            "Feishu",
            false,
            true,
            false,
        )];
        let eval = detector.evaluate(t0 + Duration::from_secs(1), &active_output, false);
        assert_eq!(eval.candidates[0].score, 70);
        assert_eq!(
            eval.event,
            Some(MeetingEvent::MeetingStarted {
                app_id: MeetingAppId::Feishu,
                bundle_id: "com.electron.lark".to_owned(),
                app_name: "Feishu".to_owned(),
                score: 70,
            })
        );
    }

    #[test]
    fn dedicated_meeting_apps_trigger_on_active_mic_or_output() {
        let t0 = Instant::now();
        for (bundle_id, expected_app) in [
            ("com.tencent.meeting", MeetingAppId::TencentMeeting),
            ("com.tencent.wemeet.helper", MeetingAppId::TencentMeeting),
            ("com.alibaba.DingTalkMac", MeetingAppId::DingTalk),
            ("com.alibaba.DingTalk-Helper", MeetingAppId::DingTalk),
            ("com.tencent.weworkmac", MeetingAppId::WeCom),
            ("us.zoom.xos", MeetingAppId::Zoom),
            ("com.microsoft.teams2", MeetingAppId::Teams),
            ("com.tinyspeck.slackmacgap", MeetingAppId::Slack),
            ("callservicesd", MeetingAppId::FaceTime),
        ] {
            let mut detector = MeetingDetector::default();
            let mic_only = vec![make_snap(10, bundle_id, "App", true, false, false)];
            let eval = detector.evaluate(t0, &mic_only, false);
            assert_eq!(eval.candidates[0].score, 65, "bundle={bundle_id}");
            assert_eq!(
                eval.event,
                Some(MeetingEvent::MeetingStarted {
                    app_id: expected_app,
                    bundle_id: bundle_id.to_owned(),
                    app_name: "App".to_owned(),
                    score: 65,
                }),
                "bundle={bundle_id}"
            );
        }
    }

    #[test]
    fn browser_video_does_not_trigger_and_duplex_call_triggers_after_sustained_mic() {
        let t0 = Instant::now();
        let mut detector = MeetingDetector::default();

        let video_only = vec![make_snap(
            50,
            "com.google.Chrome",
            "Google Chrome",
            false,
            true,
            false,
        )];
        let eval = detector.evaluate(t0, &video_only, true);
        assert_eq!(eval.state, MeetingDetectionState::Idle);
        assert_eq!(eval.event, None);
        assert_eq!(eval.candidates[0].score, 35);

        let duplex = vec![
            make_snap(50, "com.google.Chrome", "Google Chrome", false, true, false),
            make_snap(51, "com.google.Chrome", "Google Chrome", true, false, false),
        ];
        let eval_t1 = detector.evaluate(t0 + Duration::from_secs(1), &duplex, false);
        assert_eq!(eval_t1.event, None);
        assert!(matches!(
            eval_t1.state,
            MeetingDetectionState::PendingHold {
                app_id: MeetingAppId::Browser,
                ..
            }
        ));

        let eval_t2 = detector.evaluate(t0 + Duration::from_secs(3), &duplex, false);
        assert_eq!(eval_t2.event, None);

        let eval_t3 = detector.evaluate(t0 + Duration::from_secs(4), &duplex, false);
        assert_eq!(
            eval_t3.event,
            Some(MeetingEvent::MeetingStarted {
                app_id: MeetingAppId::Browser,
                bundle_id: "com.google.Chrome".to_owned(),
                app_name: "Google Chrome".to_owned(),
                score: 65,
            })
        );
    }

    #[test]
    fn wechat_rejects_short_voice_message_and_triggers_after_5s_sustained_call() {
        let t0 = Instant::now();
        let mut detector = MeetingDetector::default();

        let video = vec![make_snap(
            60,
            "com.tencent.xinWeChat",
            "WeChat",
            false,
            true,
            false,
        )];
        let eval = detector.evaluate(t0, &video, false);
        assert_eq!(eval.state, MeetingDetectionState::Idle);
        assert_eq!(eval.event, None);

        let duplex = vec![make_snap(
            60,
            "com.tencent.xinWeChat",
            "WeChat",
            true,
            true,
            false,
        )];
        assert_eq!(detector.evaluate(t0 + Duration::from_secs(1), &duplex, false).event, None);
        assert_eq!(detector.evaluate(t0 + Duration::from_secs(4), &duplex, false).event, None);

        let idle = vec![make_snap(
            60,
            "com.tencent.xinWeChat",
            "WeChat",
            false,
            false,
            false,
        )];
        assert_eq!(
            detector.evaluate(t0 + Duration::from_millis(4_500), &idle, false).state,
            MeetingDetectionState::Idle
        );

        let call_start = t0 + Duration::from_secs(10);
        assert_eq!(detector.evaluate(call_start, &duplex, false).event, None);
        assert_eq!(
            detector
                .evaluate(call_start + Duration::from_millis(4_900), &duplex, false)
                .event,
            None
        );
        let started = detector.evaluate(call_start + Duration::from_secs(5), &duplex, false);
        assert_eq!(
            started.event,
            Some(MeetingEvent::MeetingStarted {
                app_id: MeetingAppId::WeChat,
                bundle_id: "com.tencent.xinWeChat".to_owned(),
                app_name: "WeChat".to_owned(),
                score: 95,
            })
        );
    }

    #[test]
    fn self_process_never_triggers_or_blocks_grace_period_meeting_end() {
        let t0 = Instant::now();
        let mut detector = MeetingDetector::default();

        let self_only = vec![make_snap(
            1,
            "com.tencent.meeting",
            "SelfImpostor",
            true,
            true,
            true,
        )];
        let eval = detector.evaluate(t0, &self_only, true);
        assert_eq!(eval.state, MeetingDetectionState::Idle);
        assert_eq!(eval.event, None);

        let active = vec![
            self_only[0].clone(),
            make_snap(2, "com.tencent.meeting", "TencentMeeting", true, true, false),
        ];
        assert!(matches!(
            detector.evaluate(t0 + Duration::from_secs(1), &active, false).event,
            Some(MeetingEvent::MeetingStarted {
                app_id: MeetingAppId::TencentMeeting,
                ..
            })
        ));

        let ended_snaps = vec![
            self_only[0].clone(),
            make_snap(2, "com.tencent.meeting", "TencentMeeting", false, false, false),
        ];
        let grace_start = t0 + Duration::from_secs(10);
        let eval_grace = detector.evaluate(grace_start, &ended_snaps, false);
        assert_eq!(eval_grace.event, None);
        assert!(matches!(
            eval_grace.state,
            MeetingDetectionState::EndingGrace { .. }
        ));

        assert_eq!(
            detector
                .evaluate(grace_start + Duration::from_secs(14), &ended_snaps, false)
                .event,
            None
        );

        let eval_done =
            detector.evaluate(grace_start + Duration::from_secs(15), &ended_snaps, false);
        assert_eq!(eval_done.state, MeetingDetectionState::Idle);
        assert_eq!(
            eval_done.event,
            Some(MeetingEvent::MeetingEnded {
                app_id: MeetingAppId::TencentMeeting,
                bundle_id: "com.tencent.meeting".to_owned(),
                app_name: "TencentMeeting".to_owned(),
            })
        );
    }

    #[test]
    fn helper_bundle_ids_classify_for_meeting_rules_and_entertainment_blacklist() {
        let blacklist = BlacklistConfig::default();
        assert!(blacklist.is_blacklisted("com.netease.163music.helper"));
        assert!(blacklist.is_blacklisted("com.spotify.client.helper"));
        assert!(blacklist.is_blacklisted("com.spotify.client.Helper.Renderer"));
        assert!(blacklist.is_blacklisted("com.tencent.QQMusicMac.helper"));
        assert!(!blacklist.is_blacklisted("com.apple.MusicKit"));
        assert!(!blacklist.is_blacklisted("com.electron.lark.helper"));

        let netease_snap = make_snap(
            66,
            "com.netease.163music.helper",
            "NeteaseHelper",
            false,
            true,
            false,
        );
        assert!(blacklist.is_snapshot_blacklisted(&netease_snap));
        assert_eq!(blacklist.excluded_audio_object_ids(&[netease_snap]), vec![66]);

        assert_eq!(
            classify_meeting_app("com.electron.lark.helper"),
            Some(MeetingAppId::Feishu)
        );
        assert_eq!(
            classify_meeting_app("com.tinyspeck.slackmacgap.helper.renderer"),
            Some(MeetingAppId::Slack)
        );
        assert_eq!(
            classify_meeting_app("com.google.Chrome.helper"),
            Some(MeetingAppId::Browser)
        );
        assert_eq!(
            classify_meeting_app("com.tencent.xinWeChat.WeChatHelper"),
            Some(MeetingAppId::WeChat)
        );
        assert_eq!(
            classify_meeting_app("com.apple.TelephonyUtilities"),
            Some(MeetingAppId::FaceTime)
        );
        assert_eq!(
            classify_meeting_app("avconferenced"),
            Some(MeetingAppId::FaceTime)
        );
    }

    #[test]
    fn multi_daemon_apps_group_by_meeting_app_id_without_cross_contaminating_browsers() {
        let t0 = Instant::now();
        let mut detector = MeetingDetector::default();

        let facetime_snaps = vec![
            make_snap(
                10,
                "com.apple.TelephonyUtilities",
                "callservicesd",
                true,
                false,
                false,
            ),
            make_snap(
                11,
                "com.apple.avconferenced",
                "avconferenced",
                false,
                true,
                false,
            ),
        ];
        let eval = detector.evaluate(t0, &facetime_snaps, false);
        assert_eq!(eval.candidates.len(), 1);
        assert_eq!(eval.candidates[0].app_id, MeetingAppId::FaceTime);
        assert!(eval.candidates[0].has_mic);
        assert!(eval.candidates[0].has_output);
        assert_eq!(eval.candidates[0].score, 95);
        assert!(eval.candidates[0].triggers);

        let mut zoom_detector = MeetingDetector::default();
        let zoom_snaps = vec![
            make_snap(20, "us.zoom.CptHost", "CptHost", false, true, false),
            make_snap(21, "us.zoom.xos", "zoom.us", true, false, false),
        ];
        let zoom_eval = zoom_detector.evaluate(t0, &zoom_snaps, false);
        assert_eq!(zoom_eval.candidates.len(), 1);
        assert_eq!(zoom_eval.candidates[0].app_id, MeetingAppId::Zoom);
        assert_eq!(zoom_eval.candidates[0].bundle_id, "us.zoom.xos");
        assert!(zoom_eval.candidates[0].has_mic);
        assert!(zoom_eval.candidates[0].has_output);
        assert_eq!(zoom_eval.candidates[0].score, 95);

        let mut browser_detector = MeetingDetector::default();
        let mixed_browsers = vec![
            make_snap(30, "com.google.Chrome", "Google Chrome", false, true, false),
            make_snap(31, "com.apple.Safari", "Safari", true, false, false),
        ];
        let b_eval = browser_detector.evaluate(t0, &mixed_browsers, false);
        assert_eq!(b_eval.candidates.len(), 2);
        assert_eq!(b_eval.state, MeetingDetectionState::Idle);
        assert_eq!(b_eval.event, None);
    }

    #[test]
    fn wechat_mic_hold_accumulates_across_brief_output_pause() {
        let t0 = Instant::now();
        let mut detector = MeetingDetector::default();

        let duplex = vec![make_snap(
            60,
            "com.tencent.xinWeChat",
            "WeChat",
            true,
            true,
            false,
        )];
        let mic_only = vec![make_snap(
            60,
            "com.tencent.xinWeChat",
            "WeChat",
            true,
            false,
            false,
        )];

        for step in 0..=200u64 {
            let ms = step * 25;
            let now = t0 + Duration::from_millis(ms);
            let snaps = if (3_500..4_000).contains(&ms) {
                &mic_only
            } else {
                &duplex
            };
            let eval = detector.evaluate(now, snaps, false);
            if ms < 5_000 {
                assert_eq!(eval.event, None, "unexpected early trigger at {ms}ms");
            } else {
                assert_eq!(
                    eval.event,
                    Some(MeetingEvent::MeetingStarted {
                        app_id: MeetingAppId::WeChat,
                        bundle_id: "com.tencent.xinWeChat".to_owned(),
                        app_name: "WeChat".to_owned(),
                        score: 95,
                    }),
                    "expected WeChat trigger at 5000ms despite brief output pause"
                );
            }
        }
    }

    #[test]
    fn unconfirmed_short_wechat_or_browser_blip_does_not_cancel_ending_grace() {
        let t0 = Instant::now();
        let mut detector = MeetingDetector::default();

        let zoom_active = vec![make_snap(10, "us.zoom.xos", "zoom.us", true, true, false)];
        let zoom_idle = vec![make_snap(10, "us.zoom.xos", "zoom.us", false, false, false)];

        assert!(matches!(
            detector.evaluate(t0, &zoom_active, false).event,
            Some(MeetingEvent::MeetingStarted {
                app_id: MeetingAppId::Zoom,
                ..
            })
        ));

        let grace_start = t0 + Duration::from_secs(10);
        assert!(matches!(
            detector.evaluate(grace_start, &zoom_idle, false).state,
            MeetingDetectionState::EndingGrace {
                app_id: MeetingAppId::Zoom,
                ..
            }
        ));

        let zoom_idle_plus_wechat_blip = vec![
            make_snap(10, "us.zoom.xos", "zoom.us", false, false, false),
            make_snap(60, "com.tencent.xinWeChat", "WeChat", true, true, false),
            make_snap(70, "com.google.Chrome", "Google Chrome", true, true, false),
        ];
        for sec in [22, 23, 24] {
            let eval = detector.evaluate(
                t0 + Duration::from_secs(sec),
                &zoom_idle_plus_wechat_blip,
                false,
            );
            assert_eq!(eval.event, None);
            assert!(
                matches!(
                    eval.state,
                    MeetingDetectionState::EndingGrace {
                        app_id: MeetingAppId::Zoom,
                        ..
                    }
                ),
                "unconfirmed blip at t={sec}s must not cancel Zoom EndingGrace: {:?}",
                eval.state
            );
        }

        let ended = detector.evaluate(t0 + Duration::from_secs(25), &zoom_idle, false);
        assert_eq!(ended.state, MeetingDetectionState::Idle);
        assert_eq!(
            ended.event,
            Some(MeetingEvent::MeetingEnded {
                app_id: MeetingAppId::Zoom,
                bundle_id: "us.zoom.xos".to_owned(),
                app_name: "zoom.us".to_owned(),
            })
        );
    }

    #[test]
    fn set_end_grace_period_preserves_active_meeting_and_reset_clears_stale_state() {
        let mut detector = MeetingDetector::default();
        let t0 = Instant::now();
        let zoom_active = vec![make_snap(10, "us.zoom.xos", "zoom.us", true, true, false)];
        let zoom_idle = vec![make_snap(10, "us.zoom.xos", "zoom.us", false, false, false)];

        let started = detector.evaluate(t0, &zoom_active, false);
        assert!(matches!(started.event, Some(MeetingEvent::MeetingStarted { .. })));

        detector.set_end_grace_period(Duration::from_secs(3));
        let continued = detector.evaluate(t0 + Duration::from_secs(1), &zoom_active, false);
        assert_eq!(
            continued.event, None,
            "hot-updating end_grace_period must preserve active meeting and not re-emit MeetingStarted"
        );

        let grace = detector.evaluate(t0 + Duration::from_secs(2), &zoom_idle, false);
        assert!(matches!(grace.state, MeetingDetectionState::EndingGrace { .. }));

        let ended = detector.evaluate(t0 + Duration::from_secs(5), &zoom_idle, false);
        assert!(matches!(ended.event, Some(MeetingEvent::MeetingEnded { .. })));

        let started2 = detector.evaluate(t0 + Duration::from_secs(6), &zoom_active, false);
        assert!(matches!(started2.event, Some(MeetingEvent::MeetingStarted { .. })));
        detector.reset();
        let started_after_reset =
            detector.evaluate(t0 + Duration::from_secs(7), &zoom_active, false);
        assert!(
            matches!(started_after_reset.event, Some(MeetingEvent::MeetingStarted { .. })),
            "reset must clear stale active_meeting so re-enabling auto_detect emits MeetingStarted"
        );
    }

    #[test]
    fn windows_meeting_executables_classify_and_trigger_accurately() {
        let t0 = Instant::now();
        for (exe, expected_app) in [
            ("wemeetapp.exe", MeetingAppId::TencentMeeting),
            ("VooVMeetingApp.exe", MeetingAppId::TencentMeeting),
            (
                r"C:\Program Files (x86)\Tencent\WeMeet\wemeetapp.exe",
                MeetingAppId::TencentMeeting,
            ),
            ("Feishu.exe", MeetingAppId::Feishu),
            ("Lark.exe", MeetingAppId::Feishu),
            ("DingTalk.exe", MeetingAppId::DingTalk),
            ("WXWork.exe", MeetingAppId::WeCom),
            ("Zoom.exe", MeetingAppId::Zoom),
            ("CptHost.exe", MeetingAppId::Zoom),
            ("ms-teams.exe", MeetingAppId::Teams),
            ("ms-teams_modulehost.exe", MeetingAppId::Teams),
            ("MSTeams_8wekyb3d8bbwe", MeetingAppId::Teams),
            ("Slack.exe", MeetingAppId::Slack),
        ] {
            assert_eq!(classify_meeting_app(exe), Some(expected_app), "exe={exe}");
            let mut detector = MeetingDetector::default();
            let snaps = vec![make_snap(10, exe, exe, true, false, false)];
            let eval = detector.evaluate(t0, &snaps, false);
            assert_eq!(eval.candidates[0].score, 65, "exe={exe}");
            assert!(
                matches!(
                    eval.event,
                    Some(MeetingEvent::MeetingStarted { app_id, .. }) if app_id == expected_app
                ),
                "expected MeetingStarted for {exe}"
            );
        }

        // WeChat / Weixin on Windows requires 5-second sustained mic + output hold.
        for wechat_exe in ["WeChat.exe", "Weixin.exe"] {
            assert_eq!(classify_meeting_app(wechat_exe), Some(MeetingAppId::WeChat));
            let mut detector = MeetingDetector::default();
            let duplex = vec![make_snap(20, wechat_exe, "WeChat", true, true, false)];
            assert_eq!(detector.evaluate(t0, &duplex, false).event, None);
            assert_eq!(
                detector
                    .evaluate(t0 + Duration::from_secs(4), &duplex, false)
                    .event,
                None
            );
            assert!(matches!(
                detector
                    .evaluate(t0 + Duration::from_secs(5), &duplex, false)
                    .event,
                Some(MeetingEvent::MeetingStarted {
                    app_id: MeetingAppId::WeChat,
                    ..
                })
            ));
        }

        // Windows browsers require duplex mic + output sustained >= 3s and stay isolated per browser.
        for browser_exe in ["chrome.exe", "msedge.exe", "firefox.exe"] {
            assert_eq!(classify_meeting_app(browser_exe), Some(MeetingAppId::Browser));
        }
        let mut browser_detector = MeetingDetector::default();
        let mixed_win_browsers = vec![
            make_snap(30, "chrome.exe", "Chrome", false, true, false),
            make_snap(31, "msedge.exe", "Edge", true, false, false),
        ];
        assert_eq!(
            browser_detector
                .evaluate(t0, &mixed_win_browsers, false)
                .state,
            MeetingDetectionState::Idle
        );

        let chrome_duplex = vec![make_snap(30, "chrome.exe", "Chrome", true, true, false)];
        assert_eq!(
            browser_detector
                .evaluate(t0 + Duration::from_secs(1), &chrome_duplex, false)
                .event,
            None
        );
        assert!(matches!(
            browser_detector
                .evaluate(t0 + Duration::from_secs(4), &chrome_duplex, false)
                .event,
            Some(MeetingEvent::MeetingStarted {
                app_id: MeetingAppId::Browser,
                ..
            })
        ));
    }

    #[test]
    fn windows_entertainment_blacklist_and_excluded_pids_work() {
        let blacklist = BlacklistConfig::default();
        for exe in [
            "Spotify.exe",
            "QQMusic.exe",
            "cloudmusic.exe",
            "vlc.exe",
            "PotPlayerMini64.exe",
            "bilibili.exe",
            r"C:\Program Files\VideoLAN\VLC\vlc.exe",
        ] {
            assert!(blacklist.is_blacklisted(exe), "expected blacklisted: {exe}");
        }
        for meeting_exe in ["ms-teams.exe", "Feishu.exe", "wemeetapp.exe", "Zoom.exe"] {
            assert!(
                !blacklist.is_blacklisted(meeting_exe),
                "meeting exe must not be blacklisted: {meeting_exe}"
            );
        }

        let snaps = vec![
            make_snap(1, "heard-recorder.exe", "heard-recorder", true, false, true),
            make_snap(2, "Spotify.exe", "Spotify", false, true, false),
            make_snap(3, "Feishu.exe", "Feishu", true, true, false),
            make_snap(4, "cloudmusic.exe", "NetEase Music", false, true, false),
        ];
        assert_eq!(blacklist.excluded_pids(&snaps), vec![2001, 2002, 2004]);

        // Regression #10: Custom Windows full-path entries normalize to basename on storage
        // so both bare exe names and full paths match identically.
        let custom = BlacklistConfig::new(
            false,
            [r"C:\Program Files\MyMedia\CustomPlayer.exe".to_owned()],
        );
        assert!(custom.is_blacklisted("CustomPlayer.exe"));
        assert!(custom.is_blacklisted("customplayer.exe"));
        assert!(custom.is_blacklisted(r"C:\Program Files\MyMedia\CustomPlayer.exe"));
        assert!(!custom.is_blacklisted("other.exe"));
    }

    #[test]
    fn windows_parent_attribution_climbs_webview2_to_host_but_stops_at_shell_and_pid_reuse() {
        let mut table = HashMap::new();
        table.insert(
            100,
            WindowsProcNode {
                parent_pid: 1,
                exe_name: "explorer.exe".to_owned(),
                creation_time: Some(10),
            },
        );
        table.insert(
            200,
            WindowsProcNode {
                parent_pid: 100,
                exe_name: "ms-teams.exe".to_owned(),
                creation_time: Some(20),
            },
        );
        table.insert(
            201,
            WindowsProcNode {
                parent_pid: 200,
                exe_name: "ms-teams.exe".to_owned(),
                creation_time: Some(21),
            },
        );
        table.insert(
            202,
            WindowsProcNode {
                parent_pid: 201,
                exe_name: "msedgewebview2.exe".to_owned(),
                creation_time: Some(22),
            },
        );
        table.insert(
            300,
            WindowsProcNode {
                parent_pid: 100,
                exe_name: "msedgewebview2.exe".to_owned(),
                creation_time: Some(30),
            },
        );
        // PID reuse case: parent creation_time (999) > child creation_time (50)
        table.insert(
            400,
            WindowsProcNode {
                parent_pid: 100,
                exe_name: "DingTalk.exe".to_owned(),
                creation_time: Some(999),
            },
        );
        table.insert(
            401,
            WindowsProcNode {
                parent_pid: 400,
                exe_name: "msedgewebview2.exe".to_owned(),
                creation_time: Some(50),
            },
        );

        // WebView2 child of New Teams climbs to root ms-teams.exe (PID 200), stopping before explorer.exe.
        let (root_pid, root_exe, src) =
            resolve_windows_parent_attribution(202, "msedgewebview2.exe", &table);
        assert_eq!(root_pid, 200);
        assert_eq!(root_exe, "ms-teams.exe");
        assert_eq!(src, AttributionSource::ParentProcessChain);

        // WebView2 directly under explorer.exe must NOT climb into explorer.exe.
        let (root_pid, root_exe, src) =
            resolve_windows_parent_attribution(300, "msedgewebview2.exe", &table);
        assert_eq!(root_pid, 300);
        assert_eq!(root_exe, "msedgewebview2.exe");
        assert_eq!(src, AttributionSource::ProcessNameFallback);

        // PID reuse must stop climbing.
        let (root_pid, root_exe, src) =
            resolve_windows_parent_attribution(401, "msedgewebview2.exe", &table);
        assert_eq!(root_pid, 401);
        assert_eq!(root_exe, "msedgewebview2.exe");
        assert_eq!(src, AttributionSource::ProcessNameFallback);
    }
}
