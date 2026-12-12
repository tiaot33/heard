use heard_recorder::cli::{AudioCodec, ConfigPatch, RecorderConfig};
use heard_recorder::detect::rules::{
    DEFAULT_ENTERTAINMENT_BLACKLIST, normalize_process_identifier,
};
use heard_recorder::runtime::{PlatformAlert, PlatformAlertKind, RuntimeStatusSnapshot};
use std::collections::BTreeSet;

pub const TRAY_RED_HEX: u32 = 0xdc4437;
pub const TRAY_AMBER_HEX: u32 = 0xd97706;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum TokenEditAction {
    KeepExisting,
    SetNew(String),
    ClearExplicitly,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SettingsDraft {
    pub server_url: String,
    pub auth_token_input: String,
    pub auth_token_configured: bool,
    pub clear_auth_token: bool,
    pub retain_uploaded: bool,
    pub auto_detect: bool,
    pub audio_codec: AudioCodec,
    pub preroll_secs: String,
    pub end_grace_secs: String,
    pub chunk_secs: String,
    pub use_default_blacklist: bool,
    pub custom_blacklist: Vec<String>,
    pub blacklist_input: String,
}

impl SettingsDraft {
    pub fn from_config(cfg: &RecorderConfig) -> Self {
        let mut normalized = cfg.clone();
        normalized.normalize();
        Self {
            server_url: normalized.server_url.clone().unwrap_or_default(),
            auth_token_input: String::new(),
            auth_token_configured: normalized
                .auth_token
                .as_deref()
                .is_some_and(|t| !t.trim().is_empty()),
            clear_auth_token: false,
            retain_uploaded: normalized.retain_uploaded,
            auto_detect: normalized.auto_detect,
            audio_codec: normalized.audio_codec,
            preroll_secs: normalized.preroll_secs.to_string(),
            end_grace_secs: format_grace_secs(normalized.end_grace_secs),
            chunk_secs: normalized.chunk_secs.to_string(),
            use_default_blacklist: normalized.use_default_blacklist,
            custom_blacklist: normalized.custom_blacklist,
            blacklist_input: String::new(),
        }
    }

    pub fn token_action(&self) -> TokenEditAction {
        let trimmed = self.auth_token_input.trim();
        if !trimmed.is_empty() {
            TokenEditAction::SetNew(trimmed.to_owned())
        } else if self.clear_auth_token {
            TokenEditAction::ClearExplicitly
        } else {
            TokenEditAction::KeepExisting
        }
    }

    pub fn token_status_label(&self) -> &'static str {
        match self.token_action() {
            TokenEditAction::SetNew(_) => "Auth Token (new token)",
            TokenEditAction::ClearExplicitly => "Auth Token (clearing on save)",
            TokenEditAction::KeepExisting => {
                if self.auth_token_configured {
                    "Auth Token (configured)"
                } else {
                    "Auth Token (unset)"
                }
            }
        }
    }

    pub fn default_blacklist_count() -> usize {
        DEFAULT_ENTERTAINMENT_BLACKLIST.len()
    }

    pub fn add_blacklist_entry(&mut self) -> Result<Option<String>, String> {
        let norm = normalize_process_identifier(&self.blacklist_input);
        if norm.is_empty() {
            return Err("Enter an app bundle ID or process name (e.g. com.spotify.client)".into());
        }
        let mut set: BTreeSet<String> = self.custom_blacklist.iter().cloned().collect();
        let inserted = set.insert(norm.clone());
        self.custom_blacklist = set.into_iter().collect();
        self.blacklist_input.clear();
        if inserted {
            Ok(Some(norm))
        } else {
            Ok(None)
        }
    }

    pub fn remove_blacklist_entry(&mut self, app: &str) -> bool {
        let before = self.custom_blacklist.len();
        self.custom_blacklist.retain(|item| item != app);
        self.custom_blacklist.len() != before
    }

    pub fn build_validated_config(&self, persisted: &RecorderConfig) -> Result<RecorderConfig, String> {
        let preroll_secs = self
            .preroll_secs
            .trim()
            .parse::<u32>()
            .map_err(|_| "Pre-roll seconds must be a non-negative integer (0..=60)".to_owned())?;
        let chunk_secs = self
            .chunk_secs
            .trim()
            .parse::<u32>()
            .map_err(|_| "Chunk seconds must be an integer >= 1".to_owned())?;
        let end_grace_secs = self
            .end_grace_secs
            .trim()
            .parse::<f64>()
            .map_err(|_| "End grace seconds must be a positive number".to_owned())?;

        let url_trimmed = self.server_url.trim();
        let (server_url, clear_server_url) = if url_trimmed.is_empty() {
            (None, true)
        } else {
            (Some(url_trimmed.to_owned()), false)
        };

        let (auth_token, clear_auth_token) = if clear_server_url {
            (None, false)
        } else {
            match self.token_action() {
                TokenEditAction::KeepExisting => (None, false),
                TokenEditAction::SetNew(tok) => (Some(tok), false),
                TokenEditAction::ClearExplicitly => (None, true),
            }
        };

        let patch = ConfigPatch {
            server_url,
            clear_server_url,
            auth_token,
            clear_auth_token,
            retain_uploaded: Some(self.retain_uploaded),
            auto_detect: Some(self.auto_detect),
            preroll_secs: Some(preroll_secs),
            end_grace_secs: Some(end_grace_secs),
            chunk_secs: Some(chunk_secs),
            audio_codec: Some(self.audio_codec),
        };
        patch.validate().map_err(|e| e.to_string())?;

        let mut candidate = persisted.clone();
        candidate.apply_patch(&patch).map_err(|e| e.to_string())?;
        candidate.use_default_blacklist = self.use_default_blacklist;
        candidate.custom_blacklist = self.custom_blacklist.clone();
        candidate.normalize();
        candidate.validate().map_err(|e| e.to_string())?;
        Ok(candidate)
    }

    pub fn is_dirty(&self, persisted: &RecorderConfig) -> bool {
        let baseline = Self::from_config(persisted);
        self.server_url.trim() != baseline.server_url.trim()
            || !self.auth_token_input.trim().is_empty()
            || self.clear_auth_token
            || self.retain_uploaded != baseline.retain_uploaded
            || self.auto_detect != baseline.auto_detect
            || self.audio_codec != baseline.audio_codec
            || self.preroll_secs.trim() != baseline.preroll_secs
            || self.end_grace_secs.trim() != baseline.end_grace_secs
            || self.chunk_secs.trim() != baseline.chunk_secs
            || self.use_default_blacklist != baseline.use_default_blacklist
            || self.custom_blacklist != baseline.custom_blacklist
    }
}

fn format_grace_secs(val: f64) -> String {
    if (val.fract()).abs() < 1e-6 {
        format!("{val:.0}")
    } else {
        format!("{val}")
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct QuickStartDraft {
    pub title_hint: String,
    pub tags_input: String,
}

impl QuickStartDraft {
    pub fn into_start_args(&self) -> (Option<String>, Vec<String>) {
        let title_hint = {
            let t = self.title_hint.trim();
            if t.is_empty() {
                None
            } else {
                Some(t.to_owned())
            }
        };
        let mut seen = BTreeSet::new();
        let mut tags = Vec::new();
        for raw in self.tags_input.split([',', ';', '，']) {
            let trimmed = raw.trim();
            if !trimmed.is_empty() && seen.insert(trimmed.to_owned()) {
                tags.push(trimmed.to_owned());
            }
        }
        (title_hint, tags)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StatusTone {
    Idle,
    Standby,
    Recording,
    Warning,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TrayPresentation {
    pub is_recording: bool,
    pub is_standby: bool,
    pub is_sealing: bool,
    pub title_runs: Vec<(String, Option<u32>)>,
    pub tooltip: String,
    pub status_menu_label: String,
    pub outbox_menu_label: String,
    pub alert_menu_label: Option<String>,
    pub badge_text: String,
    pub badge_tone: StatusTone,
}

pub fn format_elapsed_mmss(secs: f64) -> String {
    let total = if secs.is_finite() && secs > 0.0 {
        secs.floor() as u64
    } else {
        0
    };
    let mins = total / 60;
    let rem = total % 60;
    format!("{mins:02}:{rem:02}")
}

pub fn primary_alert(alerts: &[PlatformAlert]) -> Option<&PlatformAlert> {
    alerts
        .iter()
        .find(|a| a.kind == PlatformAlertKind::WindowsExtremeLoopbackConflict)
        .or_else(|| alerts.first())
}

impl TrayPresentation {
    pub fn from_status(status: &RuntimeStatusSnapshot) -> Self {
        let state = status.state.as_str();
        let is_recording = matches!(state, "recording" | "recovering_tap");
        let is_standby = state == "standby_preroll";
        let is_sealing = state == "sealing";
        let elapsed = format_elapsed_mmss(status.recording_duration_sec);
        let top_alert = primary_alert(&status.alerts);

        let title_runs = if is_recording {
            vec![
                ("● ".to_owned(), Some(TRAY_RED_HEX)),
                (format!("REC {elapsed}"), None),
            ]
        } else if is_sealing {
            vec![("heard · Sealing".to_owned(), None)]
        } else if top_alert.is_some() {
            vec![
                ("⚠ ".to_owned(), Some(TRAY_AMBER_HEX)),
                ("heard".to_owned(), None),
            ]
        } else if is_standby {
            vec![("heard · Standby".to_owned(), None)]
        } else {
            vec![("heard".to_owned(), None)]
        };

        let status_menu_label = if is_recording {
            let rec_prefix = if state == "recovering_tap" {
                "Recovering"
            } else {
                "REC"
            };
            match status.active_meeting_app.as_deref() {
                Some(app) if !app.is_empty() => format!("Status: ● {rec_prefix} {elapsed} · {app}"),
                _ => format!("Status: ● {rec_prefix} {elapsed}"),
            }
        } else if is_standby {
            "Status: Standby (Auto-Detect)".to_owned()
        } else if is_sealing {
            "Status: Sealing recording...".to_owned()
        } else {
            "Status: Idle".to_owned()
        };

        let outbox_menu_label = if status.background_sealing_count > 0 {
            format!(
                "Outbox: {} pending · {} failed ({} sealing)",
                status.outbox_pending, status.outbox_failed, status.background_sealing_count
            )
        } else {
            format!(
                "Outbox: {} pending · {} failed",
                status.outbox_pending, status.outbox_failed
            )
        };

        let alert_menu_label = top_alert.map(|a| format!("⚠ {}", a.title));

        let mut tooltip_parts = vec![format!("heard — {}", status_menu_label.trim_start_matches("Status: "))];
        tooltip_parts.push(outbox_menu_label.clone());
        if let Some(alert) = top_alert {
            tooltip_parts.push(format!("Warning: {}", alert.title));
        }
        let tooltip = tooltip_parts.join(" | ");

        let (badge_text, badge_tone) = if is_recording {
            let label = match status.active_meeting_app.as_deref() {
                Some(app) if !app.is_empty() => format!("● REC {elapsed} · {app}"),
                _ => format!("● REC {elapsed}"),
            };
            (label, StatusTone::Recording)
        } else if top_alert.is_some() {
            ("⚠ Attention Needed".to_owned(), StatusTone::Warning)
        } else if is_standby {
            ("Standby · Auto-Detect".to_owned(), StatusTone::Standby)
        } else if is_sealing {
            ("Sealing...".to_owned(), StatusTone::Standby)
        } else {
            ("Idle".to_owned(), StatusTone::Idle)
        };

        Self {
            is_recording,
            is_standby,
            is_sealing,
            title_runs,
            tooltip,
            status_menu_label,
            outbox_menu_label,
            alert_menu_label,
            badge_text,
            badge_tone,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use heard_recorder::runtime::RuntimeStartupArgs;
    use std::path::PathBuf;

    fn sample_status() -> RuntimeStatusSnapshot {
        let startup = RuntimeStartupArgs::new(PathBuf::from("/tmp/heard-test"));
        let cfg = RecorderConfig::default();
        RuntimeStatusSnapshot::initial(&startup, &cfg, true)
    }

    #[test]
    fn settings_draft_preserves_existing_token_when_untouched() {
        let persisted = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("secret-token-123".to_owned()),
            retain_uploaded: false,
            auto_detect: false,
            audio_codec: AudioCodec::Wav,
            ..RecorderConfig::default()
        };

        let mut draft = SettingsDraft::from_config(&persisted);
        assert!(draft.auth_token_configured);
        assert_eq!(draft.token_action(), TokenEditAction::KeepExisting);
        assert!(!draft.is_dirty(&persisted));

        draft.audio_codec = AudioCodec::OggOpus;
        draft.retain_uploaded = true;
        assert!(draft.is_dirty(&persisted));

        let built = draft.build_validated_config(&persisted).unwrap();
        assert_eq!(built.auth_token.as_deref(), Some("secret-token-123"));
        assert_eq!(built.audio_codec, AudioCodec::OggOpus);
        assert!(built.retain_uploaded);
    }

    #[test]
    fn settings_draft_replaces_and_clears_token_explicitly() {
        let persisted = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("old-token".to_owned()),
            ..RecorderConfig::default()
        };

        let mut replace_draft = SettingsDraft::from_config(&persisted);
        replace_draft.auth_token_input = "  new-token-456  ".to_owned();
        assert_eq!(
            replace_draft.token_action(),
            TokenEditAction::SetNew("new-token-456".to_owned())
        );
        let replaced = replace_draft.build_validated_config(&persisted).unwrap();
        assert_eq!(replaced.auth_token.as_deref(), Some("new-token-456"));

        let mut clear_draft = SettingsDraft::from_config(&persisted);
        clear_draft.clear_auth_token = true;
        assert_eq!(clear_draft.token_action(), TokenEditAction::ClearExplicitly);
        let cleared = clear_draft.build_validated_config(&persisted).unwrap();
        assert_eq!(cleared.auth_token, None);
    }

    #[test]
    fn settings_draft_rejects_url_change_with_reused_token_unless_updated_or_cleared() {
        let persisted = RecorderConfig {
            server_url: Some("https://old.example.com".to_owned()),
            auth_token: Some("old-secret".to_owned()),
            ..RecorderConfig::default()
        };

        let mut draft = SettingsDraft::from_config(&persisted);
        draft.server_url = "https://new.example.com".to_owned();
        assert!(draft.build_validated_config(&persisted).is_err());

        draft.clear_auth_token = true;
        let ok = draft.build_validated_config(&persisted).unwrap();
        assert_eq!(ok.server_url.as_deref(), Some("https://new.example.com"));
        assert_eq!(ok.auth_token, None);
    }

    #[test]
    fn settings_draft_validates_numeric_and_url_bounds() {
        let persisted = RecorderConfig::default();

        let mut bad_url = SettingsDraft::from_config(&persisted);
        bad_url.server_url = "ftp://invalid.host".to_owned();
        assert!(bad_url.build_validated_config(&persisted).is_err());

        let mut bad_preroll = SettingsDraft::from_config(&persisted);
        bad_preroll.preroll_secs = "999".to_owned();
        assert!(bad_preroll.build_validated_config(&persisted).is_err());

        let mut bad_chunk = SettingsDraft::from_config(&persisted);
        bad_chunk.chunk_secs = "0".to_owned();
        assert!(bad_chunk.build_validated_config(&persisted).is_err());

        let mut bad_grace = SettingsDraft::from_config(&persisted);
        bad_grace.end_grace_secs = "-5".to_owned();
        assert!(bad_grace.build_validated_config(&persisted).is_err());
    }

    #[test]
    fn settings_draft_blacklist_add_normalize_dedup_and_remove() {
        let persisted = RecorderConfig::default();
        let mut draft = SettingsDraft::from_config(&persisted);

        draft.blacklist_input = "  Com.Spotify.Client  ".to_owned();
        assert_eq!(
            draft.add_blacklist_entry().unwrap(),
            Some("com.spotify.client".to_owned())
        );
        assert!(draft.blacklist_input.is_empty());

        draft.blacklist_input = "com.spotify.client".to_owned();
        assert_eq!(draft.add_blacklist_entry().unwrap(), None);

        draft.blacklist_input = "   ".to_owned();
        assert!(draft.add_blacklist_entry().is_err());

        assert!(draft.remove_blacklist_entry("com.spotify.client"));
        assert!(!draft.remove_blacklist_entry("com.spotify.client"));
        assert!(draft.custom_blacklist.is_empty());
    }

    #[test]
    fn quick_start_draft_parses_title_and_deduplicates_tags() {
        let draft = QuickStartDraft {
            title_hint: "  Weekly Sync  ".to_owned(),
            tags_input: "eng, product; eng， q4 ".to_owned(),
        };
        let (title, tags) = draft.into_start_args();
        assert_eq!(title.as_deref(), Some("Weekly Sync"));
        assert_eq!(tags, vec!["eng", "product", "q4"]);

        let empty = QuickStartDraft::default();
        assert_eq!(empty.into_start_args(), (None, Vec::<String>::new()));
    }

    #[test]
    fn tray_presentation_formats_idle_standby_recording_and_windows_conflict_alert() {
        let mut status = sample_status();
        let idle = TrayPresentation::from_status(&status);
        assert!(!idle.is_recording);
        assert_eq!(idle.title_runs, vec![("heard".to_owned(), None)]);
        assert_eq!(idle.status_menu_label, "Status: Idle");
        assert_eq!(idle.outbox_menu_label, "Outbox: 0 pending · 0 failed");
        assert_eq!(idle.alert_menu_label, None);

        status.state = "standby_preroll".to_owned();
        let standby = TrayPresentation::from_status(&status);
        assert!(standby.is_standby);
        assert_eq!(
            standby.title_runs,
            vec![("heard · Standby".to_owned(), None)]
        );
        assert_eq!(standby.status_menu_label, "Status: Standby (Auto-Detect)");

        status.state = "recording".to_owned();
        status.active_meeting_app = Some("zoom".to_owned());
        status.recording_duration_sec = 75.9;
        status.outbox_pending = 2;
        status.outbox_failed = 1;
        let rec = TrayPresentation::from_status(&status);
        assert!(rec.is_recording);
        assert_eq!(
            rec.title_runs,
            vec![
                ("● ".to_owned(), Some(TRAY_RED_HEX)),
                ("REC 01:15".to_owned(), None),
            ]
        );
        assert_eq!(rec.status_menu_label, "Status: ● REC 01:15 · zoom");
        assert_eq!(rec.outbox_menu_label, "Outbox: 2 pending · 1 failed");

        status.state = "idle".to_owned();
        status.alerts.push(PlatformAlert {
            kind: PlatformAlertKind::WindowsExtremeLoopbackConflict,
            title: "Windows Audio Loopback Conflict".to_owned(),
            message: "Switch to web meeting client".to_owned(),
            silent_secs: Some(6),
        });
        let alerted = TrayPresentation::from_status(&status);
        assert_eq!(
            alerted.alert_menu_label.as_deref(),
            Some("⚠ Windows Audio Loopback Conflict")
        );
        assert_eq!(alerted.badge_tone, StatusTone::Warning);
        assert_eq!(
            alerted.title_runs,
            vec![
                ("⚠ ".to_owned(), Some(TRAY_AMBER_HEX)),
                ("heard".to_owned(), None),
            ]
        );
    }

    #[test]
    fn format_elapsed_mmss_handles_edge_values() {
        assert_eq!(format_elapsed_mmss(0.0), "00:00");
        assert_eq!(format_elapsed_mmss(-3.0), "00:00");
        assert_eq!(format_elapsed_mmss(f64::NAN), "00:00");
        assert_eq!(format_elapsed_mmss(9.9), "00:09");
        assert_eq!(format_elapsed_mmss(65.2), "01:05");
        assert_eq!(format_elapsed_mmss(3661.0), "61:01");
    }

    #[test]
    fn settings_draft_clearing_server_url_clears_existing_token() {
        let persisted = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("tok-existing".to_owned()),
            ..RecorderConfig::default()
        };
        let mut draft = SettingsDraft::from_config(&persisted);
        draft.server_url = "   ".to_owned();
        let next = draft.build_validated_config(&persisted).unwrap();
        assert_eq!(next.server_url, None);
        assert_eq!(next.auth_token, None);
    }

    #[test]
    fn tray_presentation_formats_sealing_and_recovering_states() {
        let mut status = sample_status();
        status.state = "recovering_tap".to_owned();
        status.active_meeting_app = Some("feishu".to_owned());
        status.recording_duration_sec = 42.0;
        let recovering = TrayPresentation::from_status(&status);
        assert!(recovering.is_recording);
        assert_eq!(
            recovering.status_menu_label,
            "Status: ● Recovering 00:42 · feishu"
        );

        status.state = "sealing".to_owned();
        status.background_sealing_count = 1;
        status.outbox_pending = 3;
        let sealing = TrayPresentation::from_status(&status);
        assert!(sealing.is_sealing);
        assert_eq!(
            sealing.title_runs,
            vec![("heard · Sealing".to_owned(), None)]
        );
        assert_eq!(
            sealing.outbox_menu_label,
            "Outbox: 3 pending · 0 failed (1 sealing)"
        );
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn desktop_settings_roundtrip_with_live_recorder_runtime_handle() {
        use heard_recorder::runtime::{RecorderRuntime, RuntimeStartupArgs};
        use std::sync::atomic::{AtomicU64, Ordering};

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-desktop-runtime-roundtrip-{}-{id}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let runtime = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();
        let persisted = RecorderConfig::load(&dir).unwrap();
        let mut draft = SettingsDraft::from_config(&persisted);
        draft.server_url = "http://127.0.0.1:19876".to_owned();
        draft.auth_token_input = "desktop-secret-token".to_owned();
        draft.audio_codec = AudioCodec::OggOpus;
        draft.retain_uploaded = true;
        draft.chunk_secs = "45".to_owned();
        draft.blacklist_input = "com.spotify.client".to_owned();
        draft.add_blacklist_entry().unwrap();

        let validated = draft.build_validated_config(&persisted).unwrap();
        let saved_snap = runtime.save_and_reload_config(validated).unwrap();
        assert_eq!(saved_snap.audio_codec, AudioCodec::OggOpus);
        assert!(saved_snap.auth_token_configured);
        assert!(saved_snap.retain_uploaded);
        assert_eq!(saved_snap.chunk_secs, 45);
        assert_eq!(saved_snap.custom_blacklist, vec!["com.spotify.client"]);

        // Reopen draft from disk: token stays configured and untouched save preserves it.
        let reloaded_disk = RecorderConfig::load(&dir).unwrap();
        let mut reopened = SettingsDraft::from_config(&reloaded_disk);
        assert!(reopened.auth_token_configured);
        assert_eq!(reopened.server_url, "http://127.0.0.1:19876");
        assert_eq!(reopened.audio_codec, AudioCodec::OggOpus);
        assert!(reopened.retain_uploaded);
        assert_eq!(reopened.chunk_secs, "45");
        assert_eq!(reopened.custom_blacklist, vec!["com.spotify.client"]);

        reopened.chunk_secs = "60".to_owned();
        let second_cfg = reopened.build_validated_config(&reloaded_disk).unwrap();
        assert_eq!(
            second_cfg.auth_token.as_deref(),
            Some("desktop-secret-token")
        );
        runtime.save_and_reload_config(second_cfg).unwrap();

        let live_status = runtime.status_snapshot();
        assert!(live_status.server_configured);
        assert_eq!(live_status.audio_codec, AudioCodec::OggOpus);
        assert!(live_status.ipc_listening);

        runtime.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }
}
