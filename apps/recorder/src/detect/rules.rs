use crate::detect::{AudioProcessSnapshot, AttributionSource};
use serde::{Deserialize, Serialize};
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
pub const DEFAULT_WHITELIST_TRIGGER_HOLD_SECS: u64 = 1;
pub const MAX_WHITELIST_TRIGGER_HOLD_SECS: u64 = 60;
pub const DEFAULT_WHITELIST_TRIGGER_HOLD: Duration =
    Duration::from_secs(DEFAULT_WHITELIST_TRIGGER_HOLD_SECS);
pub const DEFAULT_END_GRACE_PERIOD: Duration = Duration::from_secs(15);
pub const MAX_ACTIVE_AUDIO_APPS_SNAPSHOT: usize = 64;
pub const MAX_ACTIVE_AUDIO_APP_NAME_BYTES: usize = 128;
pub const MAX_ACTIVE_AUDIO_APP_IDENTIFIER_BYTES: usize = 256;
pub const MAX_ACTIVE_AUDIO_MATCH_IDENTIFIERS: usize = 4;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct BuiltinBlacklistEntry {
    pub identifier: &'static str,
    pub display_name: &'static str,
    pub platform: &'static str,
}

pub const BUILTIN_BLACKLIST_ENTRIES: &[BuiltinBlacklistEntry] = &[
    BuiltinBlacklistEntry {
        identifier: "com.apple.music",
        display_name: "Apple Music",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.spotify.client",
        display_name: "Spotify",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.tencent.qqmusicmac",
        display_name: "QQ Music",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.netease.163music",
        display_name: "NetEase Cloud Music",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.kugou.mac",
        display_name: "KuGou Music",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "cn.kuwo.kuwomusic",
        display_name: "KuWo Music",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.apple.tv",
        display_name: "Apple TV",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "org.videolan.vlc",
        display_name: "VLC",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.colliderli.iina",
        display_name: "IINA",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.apple.quicktimeplayerx",
        display_name: "QuickTime Player",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "tv.danmaku.bili",
        display_name: "Bilibili",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.bilibili.bilibili",
        display_name: "Bilibili (Desktop)",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.apple.podcasts",
        display_name: "Apple Podcasts",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.audirvana.audirvana-studio",
        display_name: "Audirvana Studio",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.audirvana.audirvana-origin",
        display_name: "Audirvana Origin",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.audirvana.audirvana",
        display_name: "Audirvana",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "com.tidal.desktop",
        display_name: "TIDAL",
        platform: "macos",
    },
    BuiltinBlacklistEntry {
        identifier: "spotify.exe",
        display_name: "Spotify",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "qqmusic.exe",
        display_name: "QQ Music",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "cloudmusic.exe",
        display_name: "NetEase Cloud Music",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "kugou.exe",
        display_name: "KuGou Music",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "kwmusic.exe",
        display_name: "KuWo Music",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "vlc.exe",
        display_name: "VLC",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "potplayermini64.exe",
        display_name: "PotPlayer (64-bit)",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "potplayermini.exe",
        display_name: "PotPlayer",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "mpc-hc64.exe",
        display_name: "MPC-HC",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "mpc-be64.exe",
        display_name: "MPC-BE",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "bilibili.exe",
        display_name: "Bilibili",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "applemusic.exe",
        display_name: "Apple Music",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "itunes.exe",
        display_name: "iTunes",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "foobar2000.exe",
        display_name: "foobar2000",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "musicbee.exe",
        display_name: "MusicBee",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "tidal.exe",
        display_name: "TIDAL",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "microsoft.media.player.exe",
        display_name: "Windows Media Player",
        platform: "windows",
    },
    BuiltinBlacklistEntry {
        identifier: "wmplayer.exe",
        display_name: "Windows Media Player Legacy",
        platform: "windows",
    },
];

pub const DEFAULT_ENTERTAINMENT_BLACKLIST: &[&str] = &[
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

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BlacklistMatchKind {
    BuiltIn,
    Custom,
}

#[derive(Debug, Clone)]
pub struct BlacklistConfig {
    builtin_ids: HashSet<String>,
    custom_ids: HashSet<String>,
}

impl Default for BlacklistConfig {
    fn default() -> Self {
        Self::new(true, std::iter::empty::<String>())
    }
}

impl BlacklistConfig {
    pub fn new(include_defaults: bool, extra_bundle_ids: impl IntoIterator<Item = String>) -> Self {
        Self::with_disabled_builtins(
            include_defaults,
            std::iter::empty::<String>(),
            extra_bundle_ids,
        )
    }

    pub fn with_disabled_builtins(
        include_defaults: bool,
        disabled_builtins: impl IntoIterator<Item = String>,
        extra_bundle_ids: impl IntoIterator<Item = String>,
    ) -> Self {
        let disabled: HashSet<String> = disabled_builtins
            .into_iter()
            .map(|id| normalize_process_identifier(&id))
            .filter(|id| !id.is_empty())
            .collect();
        let mut builtin_ids = HashSet::new();
        if include_defaults {
            for &id in DEFAULT_ENTERTAINMENT_BLACKLIST {
                if !disabled.contains(id) {
                    builtin_ids.insert(id.to_owned());
                }
            }
        }
        let mut custom_ids = HashSet::new();
        for id in extra_bundle_ids {
            let norm = normalize_process_identifier(&id);
            if !norm.is_empty() {
                custom_ids.insert(norm);
            }
        }
        Self {
            builtin_ids,
            custom_ids,
        }
    }

    fn find_matching_entry(set: &HashSet<String>, norm: &str, stripped: &str) -> Option<String> {
        if set.contains(norm) {
            return Some(norm.to_owned());
        }
        if stripped != norm && set.contains(stripped) {
            return Some(stripped.to_owned());
        }
        set.iter()
            .filter(|entry| {
                matches_bundle_or_child(norm, entry) || matches_bundle_or_child(stripped, entry)
            })
            .min()
            .cloned()
    }

    pub fn matching_rule_for_identifier(
        &self,
        bundle_id: &str,
    ) -> Option<(BlacklistMatchKind, String)> {
        let norm = normalize_process_identifier(bundle_id);
        if norm.is_empty() {
            return None;
        }
        let stripped = strip_helper_suffixes(&norm);
        if let Some(rule) = Self::find_matching_entry(&self.custom_ids, &norm, stripped) {
            Some((BlacklistMatchKind::Custom, rule))
        } else {
            Self::find_matching_entry(&self.builtin_ids, &norm, stripped)
                .map(|rule| (BlacklistMatchKind::BuiltIn, rule))
        }
    }

    pub fn classify_identifier(&self, bundle_id: &str) -> Option<BlacklistMatchKind> {
        self.matching_rule_for_identifier(bundle_id)
            .map(|(kind, _)| kind)
    }

    pub fn classify_snapshot(&self, snap: &AudioProcessSnapshot) -> Option<BlacklistMatchKind> {
        let mut found = None;
        for candidate in [
            Some(snap.attributed.bundle_id.as_str()),
            snap.raw_bundle_id.as_deref(),
            Some(snap.attributed.app_name.as_str()),
        ]
        .into_iter()
        .flatten()
        {
            match self.classify_identifier(candidate) {
                Some(BlacklistMatchKind::Custom) => return Some(BlacklistMatchKind::Custom),
                Some(BlacklistMatchKind::BuiltIn) => found = Some(BlacklistMatchKind::BuiltIn),
                None => {}
            }
        }
        found
    }

    pub fn is_blacklisted(&self, bundle_id: &str) -> bool {
        self.classify_identifier(bundle_id).is_some()
    }

    pub fn is_snapshot_blacklisted(&self, snap: &AudioProcessSnapshot) -> bool {
        self.classify_snapshot(snap).is_some()
    }

    pub fn excluded_audio_object_ids(&self, snapshots: &[AudioProcessSnapshot]) -> Vec<u32> {
        let mut ids: Vec<u32> = snapshots
            .iter()
            .filter(|snap| {
                snap.audio_object_id != 0 && (snap.is_self || self.is_snapshot_blacklisted(snap))
            })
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
    Discord,
    WeLink,
    JdMe,
    Browser,
    Custom,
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
            Self::Discord => "discord",
            Self::WeLink => "welink",
            Self::JdMe => "jd_me",
            Self::Browser => "browser",
            Self::Custom => "custom",
        }
    }

    pub fn category(self) -> MeetingAppCategory {
        match self {
            Self::WeChat => MeetingAppCategory::HybridWeChat,
            Self::Browser => MeetingAppCategory::Browser,
            Self::Custom => MeetingAppCategory::CustomWhitelist,
            Self::TencentMeeting
            | Self::Feishu
            | Self::DingTalk
            | Self::WeCom
            | Self::Zoom
            | Self::Teams
            | Self::Slack
            | Self::FaceTime
            | Self::Discord
            | Self::WeLink
            | Self::JdMe => MeetingAppCategory::Dedicated,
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
    CustomWhitelist,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct BuiltinMeetingAppSpec {
    pub key: &'static str,
    pub app_id: MeetingAppId,
    pub display_name: &'static str,
    pub category: MeetingAppCategory,
    pub identifiers: &'static [&'static str],
}

const BROWSER_BASE_BUNDLE_IDS: &[&str] = &[
    "com.google.chrome",
    "com.microsoft.edgemac",
    "company.thebrowser.browser",
    "com.apple.safari",
    "com.brave.browser",
    "org.mozilla.firefox",
    "chrome.exe",
    "msedge.exe",
    "firefox.exe",
    "brave.exe",
    "arc.exe",
    "vivaldi.exe",
    "opera.exe",
];

pub const BUILTIN_MEETING_APPS: &[BuiltinMeetingAppSpec] = &[
    BuiltinMeetingAppSpec {
        key: "tencent_meeting",
        app_id: MeetingAppId::TencentMeeting,
        display_name: "Tencent Meeting (腾讯会议)",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
            "com.tencent.meeting",
            "com.tencent.tencentmeeting",
            "com.tencent.wemeet",
            "wemeetapp.exe",
            "voovmeetingapp.exe",
            "wemeetservice.exe",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "feishu",
        app_id: MeetingAppId::Feishu,
        display_name: "Feishu / Lark (飞书)",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
            "com.electron.lark",
            "com.bytedance.macos.feishu",
            "com.larksuite.larkapp",
            "feishu.exe",
            "lark.exe",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "dingtalk",
        app_id: MeetingAppId::DingTalk,
        display_name: "DingTalk (钉钉)",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
            "com.alibaba.dingtalkmac",
            "com.alibaba.dingtalk-helper",
            "com.dingtalk.mac",
            "dingtalk.exe",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "wecom",
        app_id: MeetingAppId::WeCom,
        display_name: "WeCom (企业微信)",
        category: MeetingAppCategory::Dedicated,
        identifiers: &["com.tencent.weworkmac", "wxwork.exe", "wxworkweb.exe"],
    },
    BuiltinMeetingAppSpec {
        key: "wechat",
        app_id: MeetingAppId::WeChat,
        display_name: "WeChat (微信通话 · 5s hold)",
        category: MeetingAppCategory::HybridWeChat,
        identifiers: &[
            "com.tencent.xinwechat",
            "wechat.exe",
            "weixin.exe",
            "wechatappex.exe",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "zoom",
        app_id: MeetingAppId::Zoom,
        display_name: "Zoom",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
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
    },
    BuiltinMeetingAppSpec {
        key: "teams",
        app_id: MeetingAppId::Teams,
        display_name: "Microsoft Teams",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
            "com.microsoft.teams2",
            "com.microsoft.teams",
            "ms-teams.exe",
            "ms-teams_modulehost.exe",
            "teams.exe",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "slack",
        app_id: MeetingAppId::Slack,
        display_name: "Slack",
        category: MeetingAppCategory::Dedicated,
        identifiers: &["com.tinyspeck.slackmacgap", "slack.exe"],
    },
    BuiltinMeetingAppSpec {
        key: "facetime",
        app_id: MeetingAppId::FaceTime,
        display_name: "FaceTime",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
            "com.apple.facetime",
            "callservicesd",
            "avconferenced",
            "com.apple.callservicesd",
            "com.apple.avconferenced",
            "com.apple.telephonyutilities",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "discord",
        app_id: MeetingAppId::Discord,
        display_name: "Discord",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
            "com.hnc.discord",
            "com.hnc.discordptb",
            "com.hnc.discordcanary",
            "discord.exe",
            "discordptb.exe",
            "discordcanary.exe",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "welink",
        app_id: MeetingAppId::WeLink,
        display_name: "WeLink (华为 WeLink)",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
            "com.huawei.welink",
            "com.huawei.welinkmac",
            "com.huawei.cloudlink",
            "welink.exe",
            "welinkpc.exe",
            "cloudlink.exe",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "jd_me",
        app_id: MeetingAppId::JdMe,
        display_name: "JD ME (京ME)",
        category: MeetingAppCategory::Dedicated,
        identifiers: &[
            "com.jd.me",
            "com.jd.jm",
            "com.jd.jingme",
            "jm.exe",
            "jingme.exe",
            "jdme.exe",
        ],
    },
    BuiltinMeetingAppSpec {
        key: "browser",
        app_id: MeetingAppId::Browser,
        display_name: "Web Browsers (duplex · 3s hold)",
        category: MeetingAppCategory::Browser,
        identifiers: BROWSER_BASE_BUNDLE_IDS,
    },
];

pub fn builtin_meeting_app_spec(key: &str) -> Option<&'static BuiltinMeetingAppSpec> {
    let norm = normalize_process_identifier(key);
    BUILTIN_MEETING_APPS.iter().find(|spec| spec.key == norm)
}

pub fn builtin_meeting_app_keys() -> Vec<String> {
    BUILTIN_MEETING_APPS
        .iter()
        .map(|spec| spec.key.to_owned())
        .collect()
}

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

    for spec in BUILTIN_MEETING_APPS {
        if matches_any_base(&norm, stripped, spec.identifiers)
            || (spec.app_id == MeetingAppId::Teams && norm.starts_with("msteams_"))
        {
            return Some(spec.app_id);
        }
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

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MeetingMatch {
    BuiltIn(MeetingAppId),
    Custom(String),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum AudioAppClassification {
    MeetingBuiltIn,
    MeetingCustomWhitelist,
    ExcludedBuiltIn,
    ExcludedCustom,
    Normal,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActiveAudioAppSnapshot {
    pub app_name: String,
    pub identifier: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub match_identifiers: Vec<String>,
    pub is_output_active: bool,
    pub is_input_active: bool,
    pub classification: AudioAppClassification,
}

pub fn canonical_snapshot_identifier(snap: &AudioProcessSnapshot) -> String {
    let attr = normalize_process_identifier(&snap.attributed.bundle_id);
    if let Some(raw) = snap.raw_bundle_id.as_deref() {
        let raw_norm = normalize_process_identifier(raw);
        if raw_norm.ends_with(".exe") && !attr.ends_with(".exe") {
            return raw_norm;
        }
    }
    if !attr.is_empty() {
        attr
    } else {
        normalize_process_identifier(&snap.attributed.app_name)
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ActiveMeetingTarget {
    pub app_id: MeetingAppId,
    pub bundle_id: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ProcessAudioEndpoints {
    pub render_device_id: Option<String>,
    pub capture_device_id: Option<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ResolvedMeetingAudioEndpoints {
    pub active_meeting_render_session: bool,
    pub communications_app_active: bool,
    pub active_meeting_render_device_id: Option<String>,
    pub active_meeting_capture_device_id: Option<String>,
}

fn snapshot_matches_target(
    snap: &AudioProcessSnapshot,
    matched: &MeetingMatch,
    target: &ActiveMeetingTarget,
    detector_config: &DetectorConfig,
) -> bool {
    match (target.app_id, matched) {
        (MeetingAppId::Browser, MeetingMatch::BuiltIn(MeetingAppId::Browser)) => {
            let target_norm = normalize_process_identifier(&target.bundle_id);
            let target_family = strip_helper_suffixes(&target_norm);
            let snap_family = canonical_browser_family(snap);
            matches_bundle_or_child(&snap_family, target_family)
                || matches_bundle_or_child(target_family, &snap_family)
        }
        (MeetingAppId::Custom, MeetingMatch::Custom(rule)) => {
            let target_norm = normalize_process_identifier(&target.bundle_id);
            if target_norm.is_empty() {
                return false;
            }
            if detector_config
                .match_custom_whitelist_identifier(&target_norm)
                .as_deref()
                == Some(rule.as_str())
            {
                return true;
            }
            let snap_id = canonical_snapshot_identifier(snap);
            let snap_attr = normalize_process_identifier(&snap.attributed.bundle_id);
            matches_bundle_or_child(&snap_id, &target_norm)
                || matches_bundle_or_child(&target_norm, &snap_id)
                || matches_bundle_or_child(&snap_attr, &target_norm)
                || matches_bundle_or_child(&target_norm, &snap_attr)
        }
        (target_id, MeetingMatch::BuiltIn(snap_id)) => target_id == *snap_id,
        _ => false,
    }
}

/// Resolves active meeting render/capture endpoint IDs and communications compatibility flags
/// dynamically from per-PID endpoints using the live `DetectorConfig` (respecting custom
/// whitelist entries, disabled built-in meeting rules, exclusion blacklist precedence, and
/// Windows communications-category compatibility apps like WhatsApp/8x8).
///
/// When `preferred_target` is supplied (the active/triggered meeting process group), endpoints
/// from that process group take priority over unrelated processes; otherwise duplex active
/// meeting processes take priority over simplex processes (e.g. a browser holding only a mic).
pub fn resolve_meeting_audio_endpoints<F>(
    snapshots: &[AudioProcessSnapshot],
    endpoints_by_pid: &BTreeMap<u32, ProcessAudioEndpoints>,
    detector_config: &DetectorConfig,
    preferred_target: Option<&ActiveMeetingTarget>,
    requires_device_loopback: F,
) -> ResolvedMeetingAudioEndpoints
where
    F: Fn(&str) -> bool,
{
    let mut resolved = ResolvedMeetingAudioEndpoints::default();
    // Lower rank wins: (tier, non_duplex, non_comm)
    let mut best_render: Option<((u8, u8, u8), String)> = None;
    let mut best_capture: Option<((u8, u8), String)> = None;

    for snap in snapshots {
        if snap.is_self || !snap.is_running {
            continue;
        }
        if detector_config.excluded_blacklist.is_snapshot_blacklisted(snap) {
            continue;
        }

        let meeting_match = detector_config.classify_snapshot_match(snap);
        let is_disabled_builtin = meeting_match.is_none()
            && classify_snapshot(snap)
                .is_some_and(|id| !detector_config.is_builtin_meeting_app_enabled(id));
        if is_disabled_builtin {
            continue;
        }

        let ep = endpoints_by_pid.get(&snap.audio_object_id);
        let is_comm = requires_device_loopback(&snap.attributed.bundle_id)
            || snap
                .raw_bundle_id
                .as_deref()
                .is_some_and(&requires_device_loopback);
        let non_duplex = u8::from(!(snap.is_running_input && snap.is_running_output));
        let non_comm = u8::from(!is_comm);

        if is_comm {
            resolved.communications_app_active = true;
        }

        if let Some(ref matched) = meeting_match {
            let matches_target = preferred_target.is_some_and(|t| {
                snapshot_matches_target(snap, matched, t, detector_config)
            });
            let is_browser = matches!(matched, MeetingMatch::BuiltIn(MeetingAppId::Browser));
            let tier = if matches_target {
                0
            } else if snap.is_running_input && snap.is_running_output {
                1
            } else if !is_browser {
                2
            } else {
                3
            };

            if snap.is_running_output {
                resolved.active_meeting_render_session = true;
                if let Some(dev_id) = ep.and_then(|e| e.render_device_id.as_ref()) {
                    let rank = (tier, non_duplex, non_comm);
                    if best_render.as_ref().is_none_or(|(r, _)| rank < *r) {
                        best_render = Some((rank, dev_id.clone()));
                    }
                }
            }
            if snap.is_running_input
                && let Some(dev_id) = ep.and_then(|e| e.capture_device_id.as_ref())
            {
                let rank = (tier, non_duplex);
                if best_capture.as_ref().is_none_or(|(r, _)| rank < *r) {
                    best_capture = Some((rank, dev_id.clone()));
                }
            }
        } else if is_comm
            && let Some(dev_id) = ep.and_then(|e| e.render_device_id.as_ref())
        {
            // Non-meeting Windows communications compatibility app (e.g. WhatsApp / 8x8 during
            // manual recording): preserve render endpoint routing for Device Loopback fallback
            // unless an explicitly targeted meeting app already claimed render.
            let rank = (1, non_duplex, 0);
            if best_render.as_ref().is_none_or(|(r, _)| rank < *r) {
                best_render = Some((rank, dev_id.clone()));
            }
        }
    }

    resolved.active_meeting_render_device_id = best_render.map(|(_, id)| id);
    resolved.active_meeting_capture_device_id = best_capture.map(|(_, id)| id);
    resolved
}

fn truncate_utf8_bytes(raw: &str, max_bytes: usize) -> String {
    let trimmed = raw.trim();
    if trimmed.len() <= max_bytes {
        return trimmed.to_owned();
    }
    let mut end = 0;
    for (idx, ch) in trimmed.char_indices() {
        let next = idx + ch.len_utf8();
        if next > max_bytes {
            break;
        }
        end = next;
    }
    trimmed[..end].to_owned()
}

pub fn build_active_audio_apps_snapshot(
    snapshots: &[AudioProcessSnapshot],
    detector_config: &DetectorConfig,
    blacklist: &BlacklistConfig,
) -> Vec<ActiveAudioAppSnapshot> {
    struct Aggregated {
        app_name: String,
        identifier: String,
        match_identifiers: Vec<String>,
        is_output_active: bool,
        is_input_active: bool,
        classification: AudioAppClassification,
        source_rank: u8,
    }

    fn push_bounded_identifier(list: &mut Vec<String>, raw: &str) {
        if list.len() >= MAX_ACTIVE_AUDIO_MATCH_IDENTIFIERS {
            return;
        }
        let norm = normalize_process_identifier(raw);
        if norm.is_empty()
            || norm.len() > MAX_ACTIVE_AUDIO_APP_IDENTIFIER_BYTES
            || list.iter().any(|existing| existing == &norm)
        {
            return;
        }
        list.push(norm);
    }

    fn classification_priority(c: AudioAppClassification) -> u8 {
        match c {
            AudioAppClassification::ExcludedCustom => 0,
            AudioAppClassification::ExcludedBuiltIn => 1,
            AudioAppClassification::MeetingBuiltIn => 2,
            AudioAppClassification::MeetingCustomWhitelist => 3,
            AudioAppClassification::Normal => 4,
        }
    }

    let mut by_id: BTreeMap<String, Aggregated> = BTreeMap::new();
    for snap in snapshots {
        if snap.is_self || (!snap.is_running && !snap.is_running_input && !snap.is_running_output) {
            continue;
        }
        let identifier = canonical_snapshot_identifier(snap);
        if identifier.is_empty() || identifier.len() > MAX_ACTIVE_AUDIO_APP_IDENTIFIER_BYTES {
            continue;
        }

        let classification = match blacklist.classify_snapshot(snap) {
            Some(BlacklistMatchKind::Custom) => AudioAppClassification::ExcludedCustom,
            Some(BlacklistMatchKind::BuiltIn) => AudioAppClassification::ExcludedBuiltIn,
            None => match detector_config.classify_snapshot_match(snap) {
                Some(MeetingMatch::BuiltIn(_)) => AudioAppClassification::MeetingBuiltIn,
                Some(MeetingMatch::Custom(_)) => AudioAppClassification::MeetingCustomWhitelist,
                None => AudioAppClassification::Normal,
            },
        };

        let source_rank = match snap.attributed.attribution_source {
            AttributionSource::OutermostAppBundle => 0,
            AttributionSource::ResponsibilityXpc => 1,
            AttributionSource::ParentProcessChain => 2,
            AttributionSource::CoreAudioBundleId => 3,
            AttributionSource::ProcessNameFallback => 4,
        };
        let app_name = {
            let trimmed = snap.attributed.app_name.trim();
            let raw_name = if trimmed.is_empty() {
                identifier.as_str()
            } else {
                trimmed
            };
            truncate_utf8_bytes(raw_name, MAX_ACTIVE_AUDIO_APP_NAME_BYTES)
        };

        let entry = by_id.entry(identifier.clone()).or_insert_with(|| Aggregated {
            app_name: app_name.clone(),
            identifier: identifier.clone(),
            match_identifiers: Vec::new(),
            is_output_active: false,
            is_input_active: false,
            classification,
            source_rank,
        });
        push_bounded_identifier(&mut entry.match_identifiers, &identifier);
        push_bounded_identifier(&mut entry.match_identifiers, &snap.attributed.bundle_id);
        if let Some(ref raw_id) = snap.raw_bundle_id {
            push_bounded_identifier(&mut entry.match_identifiers, raw_id);
        }
        push_bounded_identifier(&mut entry.match_identifiers, &snap.attributed.app_name);
        entry.is_output_active |= snap.is_running_output;
        entry.is_input_active |= snap.is_running_input;
        if source_rank < entry.source_rank {
            entry.app_name = app_name;
            entry.source_rank = source_rank;
        }
        if classification_priority(classification) < classification_priority(entry.classification) {
            entry.classification = classification;
        }
    }

    let mut out: Vec<ActiveAudioAppSnapshot> = by_id
        .into_values()
        .map(|a| ActiveAudioAppSnapshot {
            app_name: a.app_name,
            identifier: a.identifier,
            match_identifiers: a.match_identifiers,
            is_output_active: a.is_output_active,
            is_input_active: a.is_input_active,
            classification: a.classification,
        })
        .collect();

    out.sort_by(|a, b| {
        let a_io = a.is_output_active || a.is_input_active;
        let b_io = b.is_output_active || b.is_input_active;
        b_io.cmp(&a_io)
            .then_with(|| b.is_input_active.cmp(&a.is_input_active))
            .then_with(|| b.is_output_active.cmp(&a.is_output_active))
            .then_with(|| {
                a.app_name
                    .to_ascii_lowercase()
                    .cmp(&b.app_name.to_ascii_lowercase())
            })
            .then_with(|| a.identifier.cmp(&b.identifier))
    });
    out.truncate(MAX_ACTIVE_AUDIO_APPS_SNAPSHOT);
    out
}

#[derive(Debug, Clone)]
pub struct DetectorConfig {
    pub trigger_threshold: u32,
    pub wechat_mic_hold: Duration,
    pub browser_mic_hold: Duration,
    pub whitelist_trigger_hold: Duration,
    pub end_grace_period: Duration,
    pub use_builtin_meeting_apps: bool,
    pub disabled_builtin_meeting_apps: HashSet<String>,
    pub custom_meeting_whitelist: Vec<String>,
    pub excluded_blacklist: BlacklistConfig,
}

impl Default for DetectorConfig {
    fn default() -> Self {
        Self {
            trigger_threshold: DEFAULT_TRIGGER_THRESHOLD,
            wechat_mic_hold: DEFAULT_WECHAT_MIC_HOLD,
            browser_mic_hold: DEFAULT_BROWSER_MIC_HOLD,
            whitelist_trigger_hold: DEFAULT_WHITELIST_TRIGGER_HOLD,
            end_grace_period: DEFAULT_END_GRACE_PERIOD,
            use_builtin_meeting_apps: true,
            disabled_builtin_meeting_apps: HashSet::new(),
            custom_meeting_whitelist: Vec::new(),
            excluded_blacklist: BlacklistConfig::default(),
        }
    }
}

impl DetectorConfig {
    pub fn is_builtin_meeting_app_enabled(&self, app_id: MeetingAppId) -> bool {
        self.use_builtin_meeting_apps
            && !self.disabled_builtin_meeting_apps.contains(app_id.as_str())
    }

    pub fn match_custom_whitelist_identifier(&self, candidate: &str) -> Option<String> {
        let norm = normalize_process_identifier(candidate);
        if norm.is_empty() {
            return None;
        }
        let stripped = strip_helper_suffixes(&norm);
        for raw_entry in &self.custom_meeting_whitelist {
            let entry = normalize_process_identifier(raw_entry);
            if entry.is_empty() {
                continue;
            }
            if matches_bundle_or_child(&norm, &entry) || matches_bundle_or_child(stripped, &entry) {
                return Some(entry);
            }
        }
        None
    }

    /// Classifies a process snapshot against active meeting detection rules.
    ///
    /// Precedence:
    /// 1. `excluded_blacklist` takes precedence: blacklisted processes are excluded from audio
    ///    capture and therefore never trigger auto-recording.
    /// 2. Enabled built-in meeting apps (respecting `use_builtin_meeting_apps` and
    ///    `disabled_builtin_meeting_apps`).
    /// 3. User-configured `custom_meeting_whitelist`.
    pub fn classify_snapshot_match(&self, snap: &AudioProcessSnapshot) -> Option<MeetingMatch> {
        if self.excluded_blacklist.is_snapshot_blacklisted(snap) {
            return None;
        }
        if let Some(app_id) = classify_snapshot(snap)
            && self.is_builtin_meeting_app_enabled(app_id)
        {
            return Some(MeetingMatch::BuiltIn(app_id));
        }
        for candidate in [
            Some(snap.attributed.bundle_id.as_str()),
            snap.raw_bundle_id.as_deref(),
            Some(snap.attributed.app_name.as_str()),
        ]
        .into_iter()
        .flatten()
        {
            if let Some(matched) = self.match_custom_whitelist_identifier(candidate) {
                return Some(MeetingMatch::Custom(matched));
            }
        }
        None
    }

    pub fn is_meeting_snapshot(&self, snap: &AudioProcessSnapshot) -> bool {
        self.classify_snapshot_match(snap).is_some()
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

impl MeetingDetectionState {
    pub fn active_target(&self) -> Option<ActiveMeetingTarget> {
        match self {
            Self::InMeeting {
                app_id, bundle_id, ..
            }
            | Self::EndingGrace {
                app_id, bundle_id, ..
            }
            | Self::PendingHold {
                app_id, bundle_id, ..
            } => Some(ActiveMeetingTarget {
                app_id: *app_id,
                bundle_id: bundle_id.clone(),
            }),
            Self::Idle => None,
        }
    }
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

impl MeetingEvent {
    pub fn active_target(&self) -> Option<ActiveMeetingTarget> {
        match self {
            Self::MeetingStarted {
                app_id, bundle_id, ..
            } => Some(ActiveMeetingTarget {
                app_id: *app_id,
                bundle_id: bundle_id.clone(),
            }),
            Self::MeetingEnded { .. } => None,
        }
    }

    pub fn source_app_label(&self) -> String {
        let (app_id, bundle_id, app_name) = match self {
            Self::MeetingStarted {
                app_id,
                bundle_id,
                app_name,
                ..
            }
            | Self::MeetingEnded {
                app_id,
                bundle_id,
                app_name,
            } => (*app_id, bundle_id.as_str(), app_name.as_str()),
        };
        if app_id != MeetingAppId::Custom {
            return app_id.as_str().to_owned();
        }
        let name = app_name.trim();
        if !name.is_empty() {
            name.to_owned()
        } else {
            let bid = bundle_id.trim();
            if !bid.is_empty() {
                bid.to_owned()
            } else {
                app_id.as_str().to_owned()
            }
        }
    }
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
    Custom(String),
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
        MeetingAppId::Discord => {
            if norm == "com.hnc.discord" || norm == "discord.exe" {
                0
            } else {
                1
            }
        }
        MeetingAppId::WeLink => {
            if norm == "com.huawei.welink" || norm == "welink.exe" {
                0
            } else {
                1
            }
        }
        MeetingAppId::JdMe => {
            if matches!(
                norm.as_str(),
                "com.jd.me" | "com.jd.jm" | "jm.exe" | "jingme.exe"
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

    pub fn update_config(&mut self, config: DetectorConfig) {
        self.config = config;
    }

    pub fn config(&self) -> &DetectorConfig {
        &self.config
    }

    pub fn active_target(&self) -> Option<ActiveMeetingTarget> {
        self.active_meeting.as_ref().map(|m| ActiveMeetingTarget {
            app_id: m.app_id,
            bundle_id: m.bundle_id.clone(),
        })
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
            let Some(matched) = self.config.classify_snapshot_match(snap) else {
                continue;
            };
            let (app_id, key) = match matched {
                MeetingMatch::BuiltIn(MeetingAppId::Browser) => (
                    MeetingAppId::Browser,
                    GroupKey::Browser(canonical_browser_family(snap)),
                ),
                MeetingMatch::BuiltIn(other) => (other, GroupKey::App(other)),
                MeetingMatch::Custom(canonical_id) => {
                    (MeetingAppId::Custom, GroupKey::Custom(canonical_id))
                }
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
                MeetingAppCategory::CustomWhitelist => group.has_output || group.has_mic,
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
                MeetingAppCategory::CustomWhitelist => {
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
                    let hold_met = active && held_for >= self.config.whitelist_trigger_hold;
                    let triggers = hold_met && s >= self.config.trigger_threshold;
                    let pending = active && !hold_met && s >= self.config.trigger_threshold;
                    (s, triggers, pending, active)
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

        let (root_pid, root_exe, src) =
            resolve_windows_parent_attribution(202, "msedgewebview2.exe", &table);
        assert_eq!(root_pid, 200);
        assert_eq!(root_exe, "ms-teams.exe");
        assert_eq!(src, AttributionSource::ParentProcessChain);

        let (root_pid, root_exe, src) =
            resolve_windows_parent_attribution(300, "msedgewebview2.exe", &table);
        assert_eq!(root_pid, 300);
        assert_eq!(root_exe, "msedgewebview2.exe");
        assert_eq!(src, AttributionSource::ProcessNameFallback);

        let (root_pid, root_exe, src) =
            resolve_windows_parent_attribution(401, "msedgewebview2.exe", &table);
        assert_eq!(root_pid, 401);
        assert_eq!(root_exe, "msedgewebview2.exe");
        assert_eq!(src, AttributionSource::ProcessNameFallback);
    }

    #[test]
    fn builtin_meeting_apps_include_discord_welink_jd_me_and_match_registry_metadata() {
        let blacklist_ids: Vec<&str> = BUILTIN_BLACKLIST_ENTRIES
            .iter()
            .map(|e| e.identifier)
            .collect();
        assert_eq!(blacklist_ids, DEFAULT_ENTERTAINMENT_BLACKLIST);

        let t0 = Instant::now();
        for (id, expected) in [
            ("com.hnc.Discord", MeetingAppId::Discord),
            ("com.hnc.DiscordPTB", MeetingAppId::Discord),
            ("Discord.exe", MeetingAppId::Discord),
            ("com.huawei.welink", MeetingAppId::WeLink),
            ("WeLink.exe", MeetingAppId::WeLink),
            ("com.jd.me", MeetingAppId::JdMe),
            ("com.jd.jm", MeetingAppId::JdMe),
            ("JM.exe", MeetingAppId::JdMe),
            ("JingME.exe", MeetingAppId::JdMe),
        ] {
            assert_eq!(classify_meeting_app(id), Some(expected), "id={id}");
            let mut detector = MeetingDetector::default();
            let snaps = vec![make_snap(10, id, id, false, true, false)];
            let eval = detector.evaluate(t0, &snaps, false);
            assert!(
                matches!(
                    eval.event,
                    Some(MeetingEvent::MeetingStarted { app_id, .. }) if app_id == expected
                ),
                "expected MeetingStarted for {id}"
            );
        }
    }

    #[test]
    fn custom_whitelist_respects_hold_zero_hold_per_item_disable_and_blacklist_precedence() {
        let t0 = Instant::now();
        let cfg = DetectorConfig {
            whitelist_trigger_hold: Duration::from_secs(2),
            custom_meeting_whitelist: vec![
                "com.example.custommeet".to_owned(),
                "com.spotify.client".to_owned(),
            ],
            disabled_builtin_meeting_apps: HashSet::from(["discord".to_owned()]),
            excluded_blacklist: BlacklistConfig::default(),
            ..DetectorConfig::default()
        };
        let mut detector = MeetingDetector::new(cfg);

        // Disabled built-in Discord does not trigger.
        let discord_snaps = vec![make_snap(1, "com.hnc.Discord", "Discord", true, true, false)];
        let discord_eval = detector.evaluate(t0, &discord_snaps, false);
        assert_eq!(discord_eval.state, MeetingDetectionState::Idle);
        assert_eq!(discord_eval.event, None);

        // Blacklist takes precedence over custom whitelist for Spotify while Spotify is excluded.
        let spotify_snaps = vec![make_snap(2, "com.spotify.client", "Spotify", false, true, false)];
        let spotify_eval = detector.evaluate(t0, &spotify_snaps, false);
        assert_eq!(spotify_eval.state, MeetingDetectionState::Idle);
        assert_eq!(spotify_eval.event, None);

        // Custom whitelisted app holds for 2s before triggering, suppressing short chimes.
        let custom_snaps = vec![make_snap(
            3,
            "com.example.custommeet.helper",
            "CustomMeet",
            false,
            true,
            false,
        )];
        let eval_0 = detector.evaluate(t0, &custom_snaps, false);
        assert_eq!(eval_0.event, None);
        assert!(matches!(
            eval_0.state,
            MeetingDetectionState::PendingHold {
                app_id: MeetingAppId::Custom,
                ..
            }
        ));
        assert_eq!(
            detector
                .evaluate(t0 + Duration::from_millis(1_900), &custom_snaps, false)
                .event,
            None
        );
        let started = detector.evaluate(t0 + Duration::from_secs(2), &custom_snaps, false);
        let ev = started.event.expect("expected MeetingStarted at 2s hold");
        assert_eq!(ev.source_app_label(), "CustomMeet");
        assert!(matches!(
            ev,
            MeetingEvent::MeetingStarted {
                app_id: MeetingAppId::Custom,
                score: 70,
                ..
            }
        ));

        // Disabling Spotify in built-in blacklist allows it to trigger via custom whitelist
        // immediately when whitelist_trigger_hold == 0.
        let mut detector_zero = MeetingDetector::new(DetectorConfig {
            whitelist_trigger_hold: Duration::ZERO,
            custom_meeting_whitelist: vec!["com.spotify.client".to_owned()],
            excluded_blacklist: BlacklistConfig::with_disabled_builtins(
                true,
                ["com.spotify.client".to_owned()],
                std::iter::empty::<String>(),
            ),
            ..DetectorConfig::default()
        });
        assert!(!detector_zero.config().excluded_blacklist.is_blacklisted("com.spotify.client"));
        assert!(detector_zero.config().excluded_blacklist.is_blacklisted("com.apple.music"));
        let spot_started = detector_zero.evaluate(t0, &spotify_snaps, false);
        assert!(matches!(
            spot_started.event,
            Some(MeetingEvent::MeetingStarted {
                app_id: MeetingAppId::Custom,
                ..
            })
        ));
    }

    #[test]
    fn active_audio_apps_snapshot_classifies_deduplicates_and_caps_at_64() {
        let blacklist = BlacklistConfig::with_disabled_builtins(
            true,
            std::iter::empty::<String>(),
            ["com.custom.excluded".to_owned()],
        );
        let detector_cfg = DetectorConfig {
            custom_meeting_whitelist: vec!["com.custom.meet".to_owned()],
            excluded_blacklist: blacklist.clone(),
            ..DetectorConfig::default()
        };

        let snaps = vec![
            make_snap(1, "app.heard.desktop", "Heard", true, false, true),
            make_snap(2, "com.apple.idle", "IdleApp", false, false, false),
            make_snap(3, "com.hnc.Discord", "Discord", true, false, false),
            make_snap(4, "com.hnc.Discord", "Discord", false, true, false),
            make_snap(5, "com.custom.meet", "CustomMeet", false, true, false),
            make_snap(6, "com.spotify.client", "Spotify", false, true, false),
            make_snap(7, "com.custom.excluded", "CustomExcl", false, true, false),
            make_snap(8, "com.example.normal", "NormalApp", false, true, false),
        ];

        let active = build_active_audio_apps_snapshot(&snaps, &detector_cfg, &blacklist);
        assert_eq!(active.len(), 5, "self and idle processes must be omitted and Discord merged");

        let by_id: HashMap<&str, &ActiveAudioAppSnapshot> =
            active.iter().map(|a| (a.identifier.as_str(), a)).collect();
        let discord = by_id["com.hnc.discord"];
        assert!(discord.is_input_active && discord.is_output_active);
        assert_eq!(discord.classification, AudioAppClassification::MeetingBuiltIn);
        assert_eq!(
            by_id["com.custom.meet"].classification,
            AudioAppClassification::MeetingCustomWhitelist
        );
        assert_eq!(
            by_id["com.spotify.client"].classification,
            AudioAppClassification::ExcludedBuiltIn
        );
        assert_eq!(
            by_id["com.custom.excluded"].classification,
            AudioAppClassification::ExcludedCustom
        );
        assert_eq!(
            by_id["com.example.normal"].classification,
            AudioAppClassification::Normal
        );

        let many: Vec<AudioProcessSnapshot> = (0..100u32)
            .map(|i| {
                make_snap(
                    i + 10,
                    &format!("com.example.app{i:03}"),
                    &format!("App {i:03}"),
                    false,
                    true,
                    false,
                )
            })
            .collect();
        let capped = build_active_audio_apps_snapshot(&many, &detector_cfg, &blacklist);
        assert_eq!(capped.len(), MAX_ACTIVE_AUDIO_APPS_SNAPSHOT);

        // Huge UTF-8 app_name is truncated cleanly at char boundary <= 128 bytes;
        // oversized identifier > 256 bytes is skipped (never truncated into a bogus ID).
        let huge_name = "会议客户端".repeat(40); // 600 bytes UTF-8
        let huge_id = format!("com.example.{}", "z".repeat(300));
        let bounded = build_active_audio_apps_snapshot(
            &[
                make_snap(501, "com.example.longname", &huge_name, false, true, false),
                make_snap(502, &huge_id, "Oversized ID App", false, true, false),
            ],
            &detector_cfg,
            &blacklist,
        );
        assert_eq!(bounded.len(), 1);
        assert_eq!(bounded[0].identifier, "com.example.longname");
        assert!(bounded[0].app_name.len() <= MAX_ACTIVE_AUDIO_APP_NAME_BYTES);
        assert!(!bounded[0].app_name.is_empty());
    }

    #[test]
    fn resolve_meeting_audio_endpoints_selects_custom_whitelist_and_ignores_disabled_or_excluded() {
        let mut endpoints = BTreeMap::new();
        endpoints.insert(
            101,
            ProcessAudioEndpoints {
                render_device_id: Some("render-teams".to_owned()),
                capture_device_id: Some("mic-teams".to_owned()),
            },
        );
        endpoints.insert(
            102,
            ProcessAudioEndpoints {
                render_device_id: Some("render-zoom".to_owned()),
                capture_device_id: Some("mic-zoom".to_owned()),
            },
        );
        endpoints.insert(
            103,
            ProcessAudioEndpoints {
                render_device_id: Some("render-usb-headset".to_owned()),
                capture_device_id: Some("mic-usb-boom".to_owned()),
            },
        );

        let snapshots = vec![
            // Disabled built-in meeting app (Teams) — must NOT claim endpoint or comm flag.
            make_snap(101, "ms-teams.exe", "Microsoft Teams", true, true, false),
            // Excluded built-in meeting app (Zoom) — must NOT claim endpoint.
            make_snap(102, "zoom.exe", "Zoom", true, true, false),
            // Custom whitelisted app using a USB mic & headset — MUST be selected.
            make_snap(103, "customcall.exe", "CustomCall", true, true, false),
        ];

        let blacklist = BlacklistConfig::new(true, ["zoom.exe".to_owned()]);
        let mut disabled_builtin = HashSet::new();
        disabled_builtin.insert("teams".to_owned());
        let detector_cfg = DetectorConfig {
            disabled_builtin_meeting_apps: disabled_builtin,
            custom_meeting_whitelist: vec!["customcall.exe".to_owned()],
            excluded_blacklist: blacklist.clone(),
            ..DetectorConfig::default()
        };

        let resolved = resolve_meeting_audio_endpoints(
            &snapshots,
            &endpoints,
            &detector_cfg,
            None,
            |id| id.eq_ignore_ascii_case("ms-teams.exe"),
        );
        assert!(resolved.active_meeting_render_session);
        assert!(!resolved.communications_app_active);
        assert_eq!(
            resolved.active_meeting_render_device_id.as_deref(),
            Some("render-usb-headset")
        );
        assert_eq!(
            resolved.active_meeting_capture_device_id.as_deref(),
            Some("mic-usb-boom")
        );

        // Parent prefix rule matching check for UI parity.
        let prefix_bl = BlacklistConfig::new(true, ["com.example.suite".to_owned()]);
        assert_eq!(
            prefix_bl.matching_rule_for_identifier("com.example.suite.meet"),
            Some((BlacklistMatchKind::Custom, "com.example.suite".to_owned()))
        );
    }

    #[test]
    fn resolve_meeting_audio_endpoints_preserves_windows_compat_fallback_and_triggered_duplex_group()
    {
        // 1. Non-meeting communications-compat app (whatsapp.exe) under default config must set
        //    communications_app_active = true and preserve its render endpoint for manual fallback.
        let mut whatsapp_eps = BTreeMap::new();
        whatsapp_eps.insert(
            50,
            ProcessAudioEndpoints {
                render_device_id: Some("render-whatsapp".to_owned()),
                capture_device_id: Some("mic-whatsapp".to_owned()),
            },
        );
        let whatsapp_snaps = vec![make_snap(50, "whatsapp.exe", "WhatsApp", true, true, false)];
        let default_cfg = DetectorConfig::default();
        let compat_resolved = resolve_meeting_audio_endpoints(
            &whatsapp_snaps,
            &whatsapp_eps,
            &default_cfg,
            None,
            |id| id.eq_ignore_ascii_case("whatsapp.exe"),
        );
        assert!(compat_resolved.communications_app_active);
        assert_eq!(
            compat_resolved.active_meeting_render_device_id.as_deref(),
            Some("render-whatsapp")
        );

        // Excluded whatsapp.exe must NOT trigger communications fallback.
        let excl_cfg = DetectorConfig {
            excluded_blacklist: BlacklistConfig::new(true, ["whatsapp.exe".to_owned()]),
            ..DetectorConfig::default()
        };
        let excl_resolved = resolve_meeting_audio_endpoints(
            &whatsapp_snaps,
            &whatsapp_eps,
            &excl_cfg,
            None,
            |id| id.eq_ignore_ascii_case("whatsapp.exe"),
        );
        assert!(!excl_resolved.communications_app_active);
        assert_eq!(excl_resolved.active_meeting_render_device_id, None);

        // 2. PID 10 Chrome (capture=mic-laptop) + PID 20 customcall.exe (duplex mic-usb/out-usb):
        //    MeetingStarted(Custom) must select customcall.exe's USB mic & output, NOT Chrome's laptop mic.
        let mut mixed_eps = BTreeMap::new();
        mixed_eps.insert(
            10,
            ProcessAudioEndpoints {
                render_device_id: None,
                capture_device_id: Some("mic-laptop".to_owned()),
            },
        );
        mixed_eps.insert(
            20,
            ProcessAudioEndpoints {
                render_device_id: Some("out-usb".to_owned()),
                capture_device_id: Some("mic-usb".to_owned()),
            },
        );
        let mixed_snaps = vec![
            make_snap(10, "chrome.exe", "Google Chrome", true, false, false),
            make_snap(20, "customcall.exe", "CustomCall", true, true, false),
        ];
        let custom_cfg = DetectorConfig {
            whitelist_trigger_hold: Duration::ZERO,
            custom_meeting_whitelist: vec!["customcall.exe".to_owned()],
            ..DetectorConfig::default()
        };
        let mut detector = MeetingDetector::new(custom_cfg.clone());
        let eval = detector.evaluate(Instant::now(), &mixed_snaps, false);
        let target = eval
            .event
            .as_ref()
            .and_then(MeetingEvent::active_target)
            .expect("customcall.exe must trigger MeetingStarted(Custom)");
        assert_eq!(target.app_id, MeetingAppId::Custom);

        let triggered_resolved = resolve_meeting_audio_endpoints(
            &mixed_snaps,
            &mixed_eps,
            &custom_cfg,
            Some(&target),
            |_| false,
        );
        assert!(triggered_resolved.active_meeting_render_session);
        assert_eq!(
            triggered_resolved.active_meeting_capture_device_id.as_deref(),
            Some("mic-usb")
        );
        assert_eq!(
            triggered_resolved.active_meeting_render_device_id.as_deref(),
            Some("out-usb")
        );

        // Even before a target triggers (preferred_target = None), duplex customcall.exe must beat
        // simplex Chrome holding only the laptop mic.
        let duplex_resolved = resolve_meeting_audio_endpoints(
            &mixed_snaps,
            &mixed_eps,
            &custom_cfg,
            None,
            |_| false,
        );
        assert_eq!(
            duplex_resolved.active_meeting_capture_device_id.as_deref(),
            Some("mic-usb")
        );
        assert_eq!(
            duplex_resolved.active_meeting_render_device_id.as_deref(),
            Some("out-usb")
        );
    }

    #[test]
    fn active_audio_snapshot_preserves_bounded_msix_match_identifiers() {
        let msix_snap = AudioProcessSnapshot {
            audio_object_id: 77,
            pid: 77,
            raw_bundle_id: Some("meet.exe".to_owned()),
            attributed: AttributedApp {
                bundle_id: "com.example.suite.meet_123456789abcd".to_owned(),
                app_name: "Suite Meet".to_owned(),
                pid: 77,
                audio_object_id: 77,
                attribution_source: AttributionSource::ParentProcessChain,
            },
            is_running: true,
            is_running_input: true,
            is_running_output: true,
            is_self: false,
        };
        let blacklist = BlacklistConfig::new(true, ["com.example.suite".to_owned()]);
        let detector_cfg = DetectorConfig {
            excluded_blacklist: blacklist.clone(),
            ..DetectorConfig::default()
        };
        let apps = build_active_audio_apps_snapshot(&[msix_snap], &detector_cfg, &blacklist);
        assert_eq!(apps.len(), 1);
        assert_eq!(apps[0].identifier, "meet.exe");
        assert_eq!(apps[0].classification, AudioAppClassification::ExcludedCustom);
        assert!(apps[0].match_identifiers.len() <= MAX_ACTIVE_AUDIO_MATCH_IDENTIFIERS);
        assert!(apps[0].match_identifiers.contains(&"meet.exe".to_owned()));
        assert!(
            apps[0]
                .match_identifiers
                .contains(&"com.example.suite.meet_123456789abcd".to_owned())
        );
    }
}
