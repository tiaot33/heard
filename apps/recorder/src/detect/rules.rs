use crate::detect::AudioProcessSnapshot;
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
            let norm = normalize_bundle_id(&id);
            if !norm.is_empty() {
                bundle_ids.insert(norm);
            }
        }
        Self { bundle_ids }
    }

    pub fn is_blacklisted(&self, bundle_id: &str) -> bool {
        let norm = normalize_bundle_id(bundle_id);
        self.bundle_ids.contains(&norm)
    }

    pub fn is_snapshot_blacklisted(&self, snap: &AudioProcessSnapshot) -> bool {
        if self.is_blacklisted(&snap.attributed.bundle_id) {
            return true;
        }
        if let Some(ref raw) = snap.raw_bundle_id
            && self.is_blacklisted(raw)
        {
            return true;
        }
        false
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
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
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

pub fn normalize_bundle_id(bundle_id: &str) -> String {
    bundle_id.trim().to_ascii_lowercase()
}

pub fn classify_meeting_app(bundle_id: &str) -> Option<MeetingAppId> {
    let norm = normalize_bundle_id(bundle_id);
    if norm.is_empty() {
        return None;
    }

    if norm == "com.tencent.meeting"
        || norm == "com.tencent.tencentmeeting"
        || norm == "com.tencent.wemeet"
        || norm.starts_with("com.tencent.wemeet.")
    {
        return Some(MeetingAppId::TencentMeeting);
    }

    if matches!(
        norm.as_str(),
        "com.electron.lark" | "com.bytedance.macos.feishu" | "com.larksuite.larkapp"
    ) {
        return Some(MeetingAppId::Feishu);
    }

    if matches!(
        norm.as_str(),
        "com.alibaba.dingtalkmac" | "com.alibaba.dingtalk-helper" | "com.dingtalk.mac"
    ) {
        return Some(MeetingAppId::DingTalk);
    }

    if norm == "com.tencent.weworkmac" {
        return Some(MeetingAppId::WeCom);
    }

    if norm == "com.tencent.xinwechat" {
        return Some(MeetingAppId::WeChat);
    }

    if matches!(
        norm.as_str(),
        "us.zoom.xos" | "us.zoom.cpthost" | "us.zoom.zoomphone"
    ) {
        return Some(MeetingAppId::Zoom);
    }

    if matches!(norm.as_str(), "com.microsoft.teams2" | "com.microsoft.teams") {
        return Some(MeetingAppId::Teams);
    }

    if norm == "com.tinyspeck.slackmacgap" {
        return Some(MeetingAppId::Slack);
    }

    if matches!(
        norm.as_str(),
        "com.apple.facetime"
            | "callservicesd"
            | "avconferenced"
            | "com.apple.callservicesd"
            | "com.apple.avconferenced"
            | "com.apple.telephonyutilities"
    ) {
        return Some(MeetingAppId::FaceTime);
    }

    if matches!(
        norm.as_str(),
        "com.google.chrome"
            | "com.microsoft.edgemac"
            | "company.thebrowser.browser"
            | "com.apple.safari"
            | "com.brave.browser"
            | "org.mozilla.firefox"
    ) {
        return Some(MeetingAppId::Browser);
    }

    None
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

#[derive(Debug, Clone)]
struct ActiveMeeting {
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
    has_output: bool,
    has_mic: bool,
}

pub struct MeetingDetector {
    config: DetectorConfig,
    sustained_since: HashMap<String, Instant>,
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

    pub fn evaluate(
        &mut self,
        now: Instant,
        snapshots: &[AudioProcessSnapshot],
        bluetooth_hfp_active: bool,
    ) -> MeetingEvaluation {
        let mut grouped: BTreeMap<String, GroupedApp> = BTreeMap::new();
        for snap in snapshots {
            if snap.is_self {
                continue;
            }
            let Some(app_id) = classify_snapshot(snap) else {
                continue;
            };
            let key = normalize_bundle_id(&snap.attributed.bundle_id);
            let entry = grouped.entry(key).or_insert_with(|| GroupedApp {
                app_id,
                bundle_id: snap.attributed.bundle_id.clone(),
                app_name: snap.attributed.app_name.clone(),
                has_output: false,
                has_mic: false,
            });
            entry.has_output |= snap.is_running_output;
            entry.has_mic |= snap.is_running_input;
        }

        self.sustained_since.retain(|k, _| grouped.contains_key(k));

        let mut candidates = Vec::with_capacity(grouped.len());
        let mut any_meeting_audio_active = false;

        for (key, group) in grouped {
            let category = group.app_id.category();
            let hold_condition = match category {
                MeetingAppCategory::Dedicated => group.has_mic,
                MeetingAppCategory::HybridWeChat => group.has_mic && group.has_output,
                MeetingAppCategory::Browser => group.has_mic && group.has_output,
            };

            let held_for = if hold_condition {
                let since = *self.sustained_since.entry(key).or_insert(now);
                now.saturating_duration_since(since)
            } else {
                self.sustained_since.remove(&key);
                Duration::ZERO
            };

            let (score, triggers, pending_hold, keeps_meeting_alive) = match category {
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
                    let hold_met = duplex && held_for >= self.config.wechat_mic_hold;
                    let triggers = hold_met && s >= self.config.trigger_threshold;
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

            if keeps_meeting_alive {
                any_meeting_audio_active = true;
            }

            candidates.push(AppScoreBreakdown {
                app_id: group.app_id,
                bundle_id: group.bundle_id,
                app_name: group.app_name,
                score,
                has_output: group.has_output,
                has_mic: group.has_mic,
                sustained_mic_ms: held_for.as_millis() as u64,
                triggers,
                pending_hold,
            });
        }

        candidates.sort_by(|a, b| {
            b.triggers
                .cmp(&a.triggers)
                .then_with(|| b.score.cmp(&a.score))
                .then_with(|| a.bundle_id.cmp(&b.bundle_id))
        });

        let best_trigger = candidates.iter().find(|c| c.triggers);
        let best_pending = candidates.iter().find(|c| c.pending_hold);

        let mut event = None;
        let state = match self.active_meeting.as_mut() {
            None => {
                if let Some(winner) = best_trigger {
                    self.active_meeting = Some(ActiveMeeting {
                        app_id: winner.app_id,
                        bundle_id: winner.bundle_id.clone(),
                        app_name: winner.app_name.clone(),
                        last_score: winner.score,
                        silent_since: None,
                    });
                    event = Some(MeetingEvent::MeetingStarted {
                        app_id: winner.app_id,
                        bundle_id: winner.bundle_id.clone(),
                        app_name: winner.app_name.clone(),
                        score: winner.score,
                    });
                    MeetingDetectionState::InMeeting {
                        app_id: winner.app_id,
                        bundle_id: winner.bundle_id.clone(),
                        app_name: winner.app_name.clone(),
                        score: winner.score,
                    }
                } else if let Some(pending) = best_pending {
                    MeetingDetectionState::PendingHold {
                        app_id: pending.app_id,
                        bundle_id: pending.bundle_id.clone(),
                        app_name: pending.app_name.clone(),
                        score: pending.score,
                        held_for: Duration::from_millis(pending.sustained_mic_ms),
                    }
                } else {
                    MeetingDetectionState::Idle
                }
            }
            Some(active) => {
                if any_meeting_audio_active {
                    active.silent_since = None;
                    if let Some(winner) = best_trigger {
                        active.app_id = winner.app_id;
                        active.bundle_id = winner.bundle_id.clone();
                        active.app_name = winner.app_name.clone();
                        active.last_score = winner.score;
                    }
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

        // Watching YouTube/Bilibili: active output only -> score 30 < 65, no trigger.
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

        // Two separate Chrome helper processes: one for mic, one for output -> grouped together!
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

        // Watching WeChat video channel (output only) -> no trigger.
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

        // Short 3s voice message / brief duplex activity (< 5s) -> no trigger.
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

        // Stop at 4.5s -> resets hold timer cleanly.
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

        // Real WeChat call sustained >= 5s -> triggers cleanly!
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

        // Own recorder process using mic + tap must never trigger meeting start.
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

        // Start real Tencent Meeting alongside self.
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

        // Meeting stops audio while self is still recording -> enters grace period.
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

        // Still inside 15s grace at +14s.
        assert_eq!(
            detector
                .evaluate(grace_start + Duration::from_secs(14), &ended_snaps, false)
                .event,
            None
        );

        // At +15s grace expires -> MeetingEnded!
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
}
