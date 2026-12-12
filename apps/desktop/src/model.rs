use heard_recorder::cli::{
    AudioCodec, BlacklistDelta, ConfigPatch, MAX_BLACKLIST_ENTRY_BYTES, MAX_CHUNK_SECS,
    RecorderConfig, SettingsSaveDelta,
};
use heard_recorder::detect::rules::{
    DEFAULT_ENTERTAINMENT_BLACKLIST, normalize_process_identifier,
};
use heard_recorder::runtime::{PlatformAlert, PlatformAlertKind, RuntimeStatusSnapshot};
use std::collections::BTreeSet;
use std::fmt;

pub const TRAY_RED_HEX: u32 = 0xdc4437;
pub const TRAY_AMBER_HEX: u32 = 0xd97706;

#[derive(Clone, PartialEq, Eq)]
pub enum TokenEditAction {
    KeepExisting,
    SetNew(String),
    ClearExplicitly,
}

impl fmt::Debug for TokenEditAction {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::KeepExisting => f.write_str("KeepExisting"),
            Self::SetNew(_) => f.write_str("SetNew(<redacted>)"),
            Self::ClearExplicitly => f.write_str("ClearExplicitly"),
        }
    }
}

/// Snapshot of the persisted `config.json` state that a `SettingsDraft` was loaded from.
/// Used to build minimal `SettingsSaveDelta` patches and detect concurrent credential edits (P1-01).
#[derive(Debug, Clone, PartialEq)]
pub struct SettingsBaseline {
    pub disk_server_url: Option<String>,
    pub disk_auth_token_configured: bool,
    pub retain_uploaded: bool,
    pub auto_detect: bool,
    pub audio_codec: AudioCodec,
    pub preroll_secs: u32,
    pub end_grace_secs: f64,
    pub chunk_secs: u32,
    pub use_default_blacklist: bool,
    pub custom_blacklist: Vec<String>,
    pub load_error: Option<String>,
}

impl SettingsBaseline {
    pub fn from_config(cfg: &RecorderConfig) -> Self {
        let mut normalized = cfg.clone();
        normalized.normalize();
        Self {
            disk_server_url: normalized.server_url.clone(),
            disk_auth_token_configured: normalized
                .auth_token
                .as_deref()
                .is_some_and(|t| !t.trim().is_empty()),
            retain_uploaded: normalized.retain_uploaded,
            auto_detect: normalized.auto_detect,
            audio_codec: normalized.audio_codec,
            preroll_secs: normalized.preroll_secs,
            end_grace_secs: normalized.end_grace_secs,
            chunk_secs: normalized.chunk_secs,
            use_default_blacklist: normalized.use_default_blacklist,
            custom_blacklist: normalized.custom_blacklist,
            load_error: None,
        }
    }

    pub fn from_load_result(res: anyhow::Result<RecorderConfig>) -> (Self, SettingsDraft) {
        match res {
            Ok(cfg) => {
                let baseline = Self::from_config(&cfg);
                let draft = SettingsDraft::from_config(&cfg);
                (baseline, draft)
            }
            Err(err) => {
                let fallback = RecorderConfig::default();
                let mut baseline = Self::from_config(&fallback);
                baseline.load_error = Some(format!("{err:#}"));
                let draft = SettingsDraft::from_config(&fallback);
                (baseline, draft)
            }
        }
    }
}

#[derive(Clone, PartialEq, Eq)]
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

impl fmt::Debug for SettingsDraft {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("SettingsDraft")
            .field("server_url", &self.server_url)
            .field(
                "auth_token_input",
                &if self.auth_token_input.is_empty() {
                    "<empty>"
                } else {
                    "<redacted>"
                },
            )
            .field("auth_token_configured", &self.auth_token_configured)
            .field("clear_auth_token", &self.clear_auth_token)
            .field("retain_uploaded", &self.retain_uploaded)
            .field("auto_detect", &self.auto_detect)
            .field("audio_codec", &self.audio_codec)
            .field("preroll_secs", &self.preroll_secs)
            .field("end_grace_secs", &self.end_grace_secs)
            .field("chunk_secs", &self.chunk_secs)
            .field("use_default_blacklist", &self.use_default_blacklist)
            .field("custom_blacklist", &self.custom_blacklist)
            .field("blacklist_input", &self.blacklist_input)
            .finish()
    }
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

    pub fn token_status_label(&self, override_active: bool) -> &'static str {
        match (self.token_action(), override_active) {
            (TokenEditAction::SetNew(_), true) => "Auth Token (new token · CLI override active)",
            (TokenEditAction::SetNew(_), false) => "Auth Token (new token)",
            (TokenEditAction::ClearExplicitly, true) => {
                "Auth Token (clearing on save · CLI override active)"
            }
            (TokenEditAction::ClearExplicitly, false) => "Auth Token (clearing on save)",
            (TokenEditAction::KeepExisting, true) => {
                if self.auth_token_configured {
                    "Auth Token (configured · CLI override active)"
                } else {
                    "Auth Token (unset on disk · CLI override active)"
                }
            }
            (TokenEditAction::KeepExisting, false) => {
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
        if norm.len() > MAX_BLACKLIST_ENTRY_BYTES {
            return Err(format!(
                "Blacklist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
            ));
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

    /// Computes a minimal validated `SettingsSaveDelta` against `baseline` so untouched fields
    /// (including credentials revoked/changed externally via CLI or startup CLI/env overrides)
    /// are never clobbered or resurrected (P1-01, P1-02, P2-06, P2-21, P3-26).
    pub fn build_save_delta(
        &self,
        baseline: &SettingsBaseline,
    ) -> Result<SettingsSaveDelta, String> {
        if let Some(ref err) = baseline.load_error {
            return Err(format!(
                "Cannot save because config.json failed to load ({err}). Fix or click Reload first."
            ));
        }

        let preroll_secs = self
            .preroll_secs
            .trim()
            .parse::<u32>()
            .map_err(|_| "Pre-roll seconds must be a non-negative integer (0..=60)".to_owned())?;
        let chunk_secs = self.chunk_secs.trim().parse::<u32>().map_err(|_| {
            format!("Chunk seconds must be an integer between 1 and {MAX_CHUNK_SECS}")
        })?;
        let end_grace_secs = self
            .end_grace_secs
            .trim()
            .parse::<f64>()
            .map_err(|_| "End grace seconds must be a positive number".to_owned())?;

        // Only emit URL changes when the user actually changed the Server URL field (P2-06).
        let url_trimmed = self.server_url.trim();
        let new_url = if url_trimmed.is_empty() {
            None
        } else {
            Some(url_trimmed.to_owned())
        };
        let (server_url, clear_server_url) = if new_url == baseline.disk_server_url {
            (None, false)
        } else if let Some(u) = new_url {
            (Some(u), false)
        } else {
            // Only explicitly clear URL if it was previously configured on disk.
            (None, baseline.disk_server_url.is_some())
        };

        let (auth_token, clear_auth_token) = if clear_server_url {
            // Clearing a previously configured server_url automatically clears its token;
            // reject if the user simultaneously typed a brand new token while clearing the URL.
            match self.token_action() {
                TokenEditAction::SetNew(_) => {
                    return Err(
                        "Cannot set a new auth token while clearing server_url; enter a Server URL or leave Auth Token blank"
                            .to_owned(),
                    );
                }
                TokenEditAction::KeepExisting | TokenEditAction::ClearExplicitly => (None, false),
            }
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
            retain_uploaded: (self.retain_uploaded != baseline.retain_uploaded)
                .then_some(self.retain_uploaded),
            auto_detect: (self.auto_detect != baseline.auto_detect).then_some(self.auto_detect),
            preroll_secs: (preroll_secs != baseline.preroll_secs).then_some(preroll_secs),
            end_grace_secs: ((end_grace_secs - baseline.end_grace_secs).abs() > 1e-9)
                .then_some(end_grace_secs),
            chunk_secs: (chunk_secs != baseline.chunk_secs).then_some(chunk_secs),
            audio_codec: (self.audio_codec != baseline.audio_codec).then_some(self.audio_codec),
        };
        patch.validate().map_err(|e| e.to_string())?;

        // Validate current parsed values even when unchanged if baseline was out-of-range,
        // and enforce the URL-change + reused-token guard immediately inline in the UI.
        let mut preview = RecorderConfig {
            server_url: baseline.disk_server_url.clone(),
            auth_token: baseline
                .disk_auth_token_configured
                .then(|| "configured-placeholder".to_owned()),
            retain_uploaded: baseline.retain_uploaded,
            auto_detect: baseline.auto_detect,
            preroll_secs: baseline.preroll_secs,
            end_grace_secs: baseline.end_grace_secs,
            chunk_secs: baseline.chunk_secs,
            audio_codec: baseline.audio_codec,
            use_default_blacklist: baseline.use_default_blacklist,
            custom_blacklist: baseline.custom_blacklist.clone(),
        };
        preview.apply_patch(&patch).map_err(|e| e.to_string())?;

        let base_set: BTreeSet<String> = baseline.custom_blacklist.iter().cloned().collect();
        let next_set: BTreeSet<String> = self
            .custom_blacklist
            .iter()
            .map(|s| normalize_process_identifier(s))
            .filter(|s| !s.is_empty())
            .collect();
        for app in &next_set {
            if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
                return Err(format!(
                    "Blacklist entry exceeds maximum length of {MAX_BLACKLIST_ENTRY_BYTES} bytes"
                ));
            }
        }
        let added_apps: Vec<String> = next_set.difference(&base_set).cloned().collect();
        let removed_apps: Vec<String> = base_set.difference(&next_set).cloned().collect();
        let use_default_blacklist = (self.use_default_blacklist != baseline.use_default_blacklist)
            .then_some(self.use_default_blacklist);

        preview.use_default_blacklist = self.use_default_blacklist;
        preview.custom_blacklist = next_set.into_iter().collect();
        preview.normalize();
        preview.validate().map_err(|e| e.to_string())?;

        Ok(SettingsSaveDelta {
            patch,
            blacklist: BlacklistDelta {
                added_apps,
                removed_apps,
                use_default_blacklist,
            },
            expected_disk_server_url: Some(baseline.disk_server_url.clone()),
            expected_disk_auth_token_configured: Some(baseline.disk_auth_token_configured),
        })
    }

    pub fn is_dirty(&self, baseline: &SettingsBaseline) -> bool {
        let base_url = baseline.disk_server_url.as_deref().unwrap_or("");
        self.server_url.trim() != base_url.trim()
            || !self.auth_token_input.trim().is_empty()
            || self.clear_auth_token
            || self.retain_uploaded != baseline.retain_uploaded
            || self.auto_detect != baseline.auto_detect
            || self.audio_codec != baseline.audio_codec
            || self.preroll_secs.trim() != baseline.preroll_secs.to_string()
            || self.end_grace_secs.trim() != format_grace_secs(baseline.end_grace_secs)
            || self.chunk_secs.trim() != baseline.chunk_secs.to_string()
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

/// Structural memoization key for `set_tray(...)` (P1-03).
/// On Windows, `elapsed_whole_secs` is always `None` so Win32 `HMENU` IDs and callbacks
/// are NEVER churned while recording (preventing dropped Stop/Quit clicks in open popup menus).
/// On macOS, `elapsed_whole_secs` changes at most once per second while recording.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TrayRenderKey {
    pub state: String,
    pub active_meeting_app: Option<String>,
    pub elapsed_whole_secs: Option<u64>,
    pub outbox_pending: usize,
    pub outbox_failed: usize,
    pub background_sealing_count: usize,
    pub auto_detect: bool,
    pub settings_open: bool,
    pub primary_alert_title: Option<String>,
    pub tray_error: Option<String>,
}

impl TrayRenderKey {
    pub fn from_state(
        status: &RuntimeStatusSnapshot,
        settings_open: bool,
        tray_error: Option<&str>,
        is_windows: bool,
    ) -> Self {
        let is_recording = matches!(status.state.as_str(), "recording" | "recovering_tap");
        let elapsed_whole_secs = if is_recording && !is_windows {
            let secs = if status.recording_duration_sec.is_finite()
                && status.recording_duration_sec > 0.0
            {
                status.recording_duration_sec.floor() as u64
            } else {
                0
            };
            Some(secs)
        } else {
            None
        };
        Self {
            state: status.state.clone(),
            active_meeting_app: status.active_meeting_app.clone(),
            elapsed_whole_secs,
            outbox_pending: status.outbox_pending,
            outbox_failed: status.outbox_failed,
            background_sealing_count: status.background_sealing_count,
            auto_detect: status.auto_detect,
            settings_open,
            primary_alert_title: primary_alert(&status.alerts).map(|a| a.title.clone()),
            tray_error: tray_error.map(truncate_tray_error),
        }
    }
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
    pub error_menu_label: Option<String>,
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

pub fn truncate_tray_error(msg: &str) -> String {
    let one_line = msg.lines().next().unwrap_or(msg).trim();
    const MAX_CHARS: usize = 84;
    if one_line.chars().count() <= MAX_CHARS {
        one_line.to_owned()
    } else {
        let mut out: String = one_line.chars().take(MAX_CHARS - 1).collect();
        out.push('…');
        out
    }
}

pub fn primary_alert(alerts: &[PlatformAlert]) -> Option<&PlatformAlert> {
    alerts
        .iter()
        .find(|a| a.kind == PlatformAlertKind::WindowsExtremeLoopbackConflict)
        .or_else(|| alerts.first())
}

impl TrayPresentation {
    pub fn from_status(status: &RuntimeStatusSnapshot) -> Self {
        Self::from_status_for_os(status, cfg!(target_os = "windows"), None)
    }

    pub fn from_status_for_os(
        status: &RuntimeStatusSnapshot,
        is_windows: bool,
        tray_error: Option<&str>,
    ) -> Self {
        let state = status.state.as_str();
        let is_recording = matches!(state, "recording" | "recovering_tap");
        let is_standby = state == "standby_preroll";
        let is_sealing = state == "sealing";
        let elapsed = format_elapsed_mmss(status.recording_duration_sec);
        let top_alert = primary_alert(&status.alerts);

        // Keep critical alerts visually surfaced even during active recording (P2-12).
        let title_runs = if is_recording {
            if is_windows {
                if top_alert.is_some() {
                    vec![
                        ("⚠ ".to_owned(), Some(TRAY_AMBER_HEX)),
                        ("REC".to_owned(), Some(TRAY_RED_HEX)),
                    ]
                } else {
                    vec![("● REC".to_owned(), Some(TRAY_RED_HEX))]
                }
            } else if top_alert.is_some() {
                vec![
                    ("⚠ ".to_owned(), Some(TRAY_AMBER_HEX)),
                    ("● ".to_owned(), Some(TRAY_RED_HEX)),
                    (format!("REC {elapsed}"), None),
                ]
            } else {
                vec![
                    ("● ".to_owned(), Some(TRAY_RED_HEX)),
                    (format!("REC {elapsed}"), None),
                ]
            }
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

        // On Windows, omit ticking MM:SS from tray menu/tooltip so Win32 HMENU stays stable (P1-03).
        let status_menu_label = if is_recording {
            let rec_prefix = if state == "recovering_tap" {
                "Recovering"
            } else {
                "REC"
            };
            if is_windows {
                match status.active_meeting_app.as_deref() {
                    Some(app) if !app.is_empty() => format!("Status: ● {rec_prefix} · {app}"),
                    _ => format!("Status: ● {rec_prefix}"),
                }
            } else {
                match status.active_meeting_app.as_deref() {
                    Some(app) if !app.is_empty() => {
                        format!("Status: ● {rec_prefix} {elapsed} · {app}")
                    }
                    _ => format!("Status: ● {rec_prefix} {elapsed}"),
                }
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
        let error_menu_label =
            tray_error.map(|e| format!("⚠ Last Error: {}", truncate_tray_error(e)));

        let mut tooltip_parts = vec![format!(
            "heard — {}",
            status_menu_label.trim_start_matches("Status: ")
        )];
        tooltip_parts.push(outbox_menu_label.clone());
        if let Some(alert) = top_alert {
            tooltip_parts.push(format!("Warning: {}", alert.title));
        }
        let tooltip = tooltip_parts.join(" | ");

        // Settings header badge always shows live elapsed MM:SS on all OSes (inside Settings UI).
        let (badge_text, badge_tone) = if is_recording {
            let label = match status.active_meeting_app.as_deref() {
                Some(app) if !app.is_empty() => format!("● REC {elapsed} · {app}"),
                _ => format!("● REC {elapsed}"),
            };
            if top_alert.is_some() {
                (format!("⚠ {label}"), StatusTone::Warning)
            } else {
                (label, StatusTone::Recording)
            }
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
            error_menu_label,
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
    fn settings_draft_debug_and_token_action_debug_redact_secrets() {
        let mut draft = SettingsDraft::from_config(&RecorderConfig::default());
        draft.auth_token_input = "super-secret-desktop-tok-999".to_owned();
        let dbg_draft = format!("{draft:?}");
        assert!(
            !dbg_draft.contains("super-secret-desktop-tok-999"),
            "SettingsDraft Debug leaked token: {dbg_draft}"
        );
        assert!(dbg_draft.contains("<redacted>"));

        let action = draft.token_action();
        let dbg_action = format!("{action:?}");
        assert!(
            !dbg_action.contains("super-secret-desktop-tok-999"),
            "TokenEditAction Debug leaked token: {dbg_action}"
        );
        assert!(dbg_action.contains("<redacted>"));
    }

    #[test]
    fn settings_draft_builds_minimal_delta_preserving_untouched_credentials() {
        let persisted = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("secret-token-123".to_owned()),
            retain_uploaded: false,
            auto_detect: false,
            audio_codec: AudioCodec::Wav,
            ..RecorderConfig::default()
        };

        let baseline = SettingsBaseline::from_config(&persisted);
        let mut draft = SettingsDraft::from_config(&persisted);
        assert!(draft.auth_token_configured);
        assert_eq!(draft.token_action(), TokenEditAction::KeepExisting);
        assert!(!draft.is_dirty(&baseline));

        draft.audio_codec = AudioCodec::OggOpus;
        draft.retain_uploaded = true;
        assert!(draft.is_dirty(&baseline));

        let delta = draft.build_save_delta(&baseline).unwrap();
        assert_eq!(delta.patch.server_url, None);
        assert!(!delta.patch.clear_server_url);
        assert_eq!(delta.patch.auth_token, None);
        assert!(!delta.patch.clear_auth_token);
        assert_eq!(delta.patch.audio_codec, Some(AudioCodec::OggOpus));
        assert_eq!(delta.patch.retain_uploaded, Some(true));
        assert_eq!(delta.patch.chunk_secs, None);
    }

    #[test]
    fn empty_server_url_when_already_unset_preserves_untouched_token_and_allows_new_token() {
        // P2-06: server_url is unset on disk, auth_token already configured (or user enters new token).
        let persisted = RecorderConfig {
            server_url: None,
            auth_token: Some("pre-existing-token".to_owned()),
            ..RecorderConfig::default()
        };
        let baseline = SettingsBaseline::from_config(&persisted);

        // Editing unrelated field while server_url stays empty must NOT emit clear_server_url!
        let mut draft = SettingsDraft::from_config(&persisted);
        draft.retain_uploaded = true;
        let delta = draft.build_save_delta(&baseline).unwrap();
        assert!(!delta.patch.clear_server_url);
        assert!(!delta.patch.clear_auth_token);
        assert_eq!(delta.patch.auth_token, None);

        // Entering a new token while server_url is unset must NOT be silently dropped!
        let mut token_only = SettingsDraft::from_config(&RecorderConfig::default());
        let empty_base = SettingsBaseline::from_config(&RecorderConfig::default());
        token_only.auth_token_input = "new-staged-token".to_owned();
        let tok_delta = token_only.build_save_delta(&empty_base).unwrap();
        assert!(!tok_delta.patch.clear_server_url);
        assert_eq!(
            tok_delta.patch.auth_token.as_deref(),
            Some("new-staged-token")
        );
    }

    #[test]
    fn load_error_baseline_refuses_save_so_corrupt_config_is_not_overwritten() {
        let (baseline, draft) =
            SettingsBaseline::from_load_result(Err(anyhow::anyhow!("invalid JSON at line 2")));
        let err = draft.build_save_delta(&baseline).unwrap_err();
        assert!(err.contains("failed to load"), "unexpected error: {err}");
    }

    #[test]
    fn settings_draft_replaces_and_clears_token_explicitly() {
        let persisted = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("old-token".to_owned()),
            ..RecorderConfig::default()
        };
        let baseline = SettingsBaseline::from_config(&persisted);

        let mut replace_draft = SettingsDraft::from_config(&persisted);
        replace_draft.auth_token_input = "  new-token-456  ".to_owned();
        assert_eq!(
            replace_draft.token_action(),
            TokenEditAction::SetNew("new-token-456".to_owned())
        );
        let replaced = replace_draft.build_save_delta(&baseline).unwrap();
        assert_eq!(replaced.patch.auth_token.as_deref(), Some("new-token-456"));

        let mut clear_draft = SettingsDraft::from_config(&persisted);
        clear_draft.clear_auth_token = true;
        assert_eq!(clear_draft.token_action(), TokenEditAction::ClearExplicitly);
        let cleared = clear_draft.build_save_delta(&baseline).unwrap();
        assert!(cleared.patch.clear_auth_token);
        assert_eq!(cleared.patch.auth_token, None);
    }

    #[test]
    fn settings_draft_rejects_url_change_with_reused_token_unless_updated_or_cleared() {
        let persisted = RecorderConfig {
            server_url: Some("https://old.example.com".to_owned()),
            auth_token: Some("old-secret".to_owned()),
            ..RecorderConfig::default()
        };
        let baseline = SettingsBaseline::from_config(&persisted);

        let mut draft = SettingsDraft::from_config(&persisted);
        draft.server_url = "https://new.example.com".to_owned();
        assert!(draft.build_save_delta(&baseline).is_err());

        draft.clear_auth_token = true;
        let ok = draft.build_save_delta(&baseline).unwrap();
        assert_eq!(
            ok.patch.server_url.as_deref(),
            Some("https://new.example.com")
        );
        assert!(ok.patch.clear_auth_token);
    }

    #[test]
    fn settings_draft_validates_numeric_url_chunk_upper_bound_and_blacklist_length() {
        let persisted = RecorderConfig::default();
        let baseline = SettingsBaseline::from_config(&persisted);

        let mut bad_url = SettingsDraft::from_config(&persisted);
        bad_url.server_url = "ftp://invalid.host".to_owned();
        assert!(bad_url.build_save_delta(&baseline).is_err());

        let mut bad_preroll = SettingsDraft::from_config(&persisted);
        bad_preroll.preroll_secs = "999".to_owned();
        assert!(bad_preroll.build_save_delta(&baseline).is_err());

        let mut bad_chunk_zero = SettingsDraft::from_config(&persisted);
        bad_chunk_zero.chunk_secs = "0".to_owned();
        assert!(bad_chunk_zero.build_save_delta(&baseline).is_err());

        // P2-21: WAV 4 GiB header limit rejects huge chunk_secs (e.g. 86400s).
        let mut bad_chunk_huge = SettingsDraft::from_config(&persisted);
        bad_chunk_huge.chunk_secs = "86400".to_owned();
        assert!(bad_chunk_huge.build_save_delta(&baseline).is_err());

        let mut bad_grace = SettingsDraft::from_config(&persisted);
        bad_grace.end_grace_secs = "-5".to_owned();
        assert!(bad_grace.build_save_delta(&baseline).is_err());

        // P3-26: Oversized blacklist entry rejected inline.
        let mut bad_bl = SettingsDraft::from_config(&persisted);
        bad_bl.blacklist_input = "a".repeat(MAX_BLACKLIST_ENTRY_BYTES + 1);
        assert!(bad_bl.add_blacklist_entry().is_err());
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
    fn windows_tray_key_and_presentation_stay_stable_across_recording_timer_ticks() {
        // P1-03 regression test: recording ticks must NOT rebuild Win32 tray HMENU!
        let mut status = sample_status();
        status.state = "recording".to_owned();
        status.active_meeting_app = Some("zoom.exe".to_owned());
        status.recording_duration_sec = 1.25;

        let key_t1 = TrayRenderKey::from_state(&status, false, None, true);
        let pres_t1 = TrayPresentation::from_status_for_os(&status, true, None);

        status.recording_duration_sec = 75.75;
        let key_t2 = TrayRenderKey::from_state(&status, false, None, true);
        let pres_t2 = TrayPresentation::from_status_for_os(&status, true, None);

        assert_eq!(
            key_t1, key_t2,
            "Windows TrayRenderKey must stay identical across recording timer ticks"
        );
        assert_eq!(pres_t1.status_menu_label, "Status: ● REC · zoom.exe");
        assert_eq!(pres_t1.status_menu_label, pres_t2.status_menu_label);
        assert_eq!(pres_t1.tooltip, pres_t2.tooltip);
        // Inside Settings UI, badge still reflects live elapsed seconds.
        assert_eq!(pres_t1.badge_text, "● REC 00:01 · zoom.exe");
        assert_eq!(pres_t2.badge_text, "● REC 01:15 · zoom.exe");
    }

    #[test]
    fn macos_tray_key_updates_at_whole_second_granularity_not_250ms_subticks() {
        let mut status = sample_status();
        status.state = "recording".to_owned();
        status.recording_duration_sec = 10.10;
        let k1 = TrayRenderKey::from_state(&status, false, None, false);

        status.recording_duration_sec = 10.85;
        let k2 = TrayRenderKey::from_state(&status, false, None, false);
        assert_eq!(k1, k2, "sub-second ticks should not trigger set_tray");

        status.recording_duration_sec = 11.05;
        let k3 = TrayRenderKey::from_state(&status, false, None, false);
        assert_ne!(k1, k3, "whole-second tick updates macOS menu bar timer");
    }

    #[test]
    fn tray_presentation_keeps_critical_alert_visible_while_recording_and_surfaces_tray_errors() {
        let mut status = sample_status();
        status.state = "recording".to_owned();
        status.active_meeting_app = Some("teams".to_owned());
        status.recording_duration_sec = 42.0;
        status.alerts.push(PlatformAlert {
            kind: PlatformAlertKind::WindowsExtremeLoopbackConflict,
            title: "Windows Audio Loopback Conflict".to_owned(),
            message: "Switch to web meeting client".to_owned(),
            silent_secs: Some(6),
        });

        // P2-12 + P2-14
        let pres = TrayPresentation::from_status_for_os(
            &status,
            false,
            Some("Start failed: mic busy\nstack detail"),
        );
        assert_eq!(pres.badge_tone, StatusTone::Warning);
        assert!(pres.badge_text.starts_with("⚠ ● REC 00:42"));
        assert_eq!(
            pres.alert_menu_label.as_deref(),
            Some("⚠ Windows Audio Loopback Conflict")
        );
        assert_eq!(
            pres.error_menu_label.as_deref(),
            Some("⚠ Last Error: Start failed: mic busy")
        );
        assert!(pres.title_runs.iter().any(|(t, _)| t.contains('⚠')));
    }

    #[test]
    fn tray_presentation_formats_idle_standby_recording_and_windows_conflict_alert() {
        let mut status = sample_status();
        let idle = TrayPresentation::from_status_for_os(&status, false, None);
        assert!(!idle.is_recording);
        assert_eq!(idle.title_runs, vec![("heard".to_owned(), None)]);
        assert_eq!(idle.status_menu_label, "Status: Idle");
        assert_eq!(idle.outbox_menu_label, "Outbox: 0 pending · 0 failed");
        assert_eq!(idle.alert_menu_label, None);

        status.state = "standby_preroll".to_owned();
        let standby = TrayPresentation::from_status_for_os(&status, false, None);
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
        let rec = TrayPresentation::from_status_for_os(&status, false, None);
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
        let alerted = TrayPresentation::from_status_for_os(&status, false, None);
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
    fn settings_draft_clearing_configured_server_url_emits_clear_server_url() {
        let persisted = RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("tok-existing".to_owned()),
            ..RecorderConfig::default()
        };
        let baseline = SettingsBaseline::from_config(&persisted);
        let mut draft = SettingsDraft::from_config(&persisted);
        draft.server_url = "   ".to_owned();
        let delta = draft.build_save_delta(&baseline).unwrap();
        assert!(delta.patch.clear_server_url);
        assert_eq!(delta.patch.server_url, None);
    }

    #[test]
    fn tray_presentation_formats_sealing_and_recovering_states() {
        let mut status = sample_status();
        status.state = "recovering_tap".to_owned();
        status.active_meeting_app = Some("feishu".to_owned());
        status.recording_duration_sec = 42.0;
        let recovering = TrayPresentation::from_status_for_os(&status, false, None);
        assert!(recovering.is_recording);
        assert_eq!(
            recovering.status_menu_label,
            "Status: ● Recovering 00:42 · feishu"
        );

        status.state = "sealing".to_owned();
        status.background_sealing_count = 1;
        status.outbox_pending = 3;
        let sealing = TrayPresentation::from_status_for_os(&status, false, None);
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
        let dir = std::env::temp_dir().join(format!("hd-rt-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let runtime = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();
        let (baseline, mut draft) = SettingsBaseline::from_load_result(RecorderConfig::load(&dir));
        draft.server_url = "http://127.0.0.1:19876".to_owned();
        draft.auth_token_input = "desktop-secret-token".to_owned();
        draft.audio_codec = AudioCodec::OggOpus;
        draft.retain_uploaded = true;
        draft.chunk_secs = "45".to_owned();
        draft.blacklist_input = "com.spotify.client".to_owned();
        draft.add_blacklist_entry().unwrap();

        let delta = draft.build_save_delta(&baseline).unwrap();
        let saved_snap = runtime.apply_settings_delta(delta).unwrap();
        assert_eq!(saved_snap.audio_codec, AudioCodec::OggOpus);
        assert!(saved_snap.auth_token_configured);
        assert!(saved_snap.retain_uploaded);
        assert_eq!(saved_snap.chunk_secs, 45);
        assert_eq!(saved_snap.custom_blacklist, vec!["com.spotify.client"]);

        // Reopen draft from disk: token stays configured and untouched save preserves it.
        let (baseline2, mut reopened) =
            SettingsBaseline::from_load_result(RecorderConfig::load(&dir));
        assert!(reopened.auth_token_configured);
        assert_eq!(reopened.server_url, "http://127.0.0.1:19876");
        assert_eq!(reopened.audio_codec, AudioCodec::OggOpus);
        assert!(reopened.retain_uploaded);
        assert_eq!(reopened.chunk_secs, "45");
        assert_eq!(reopened.custom_blacklist, vec!["com.spotify.client"]);

        reopened.chunk_secs = "60".to_owned();
        let delta2 = reopened.build_save_delta(&baseline2).unwrap();
        runtime.apply_settings_delta(delta2).unwrap();
        let disk_after = RecorderConfig::load(&dir).unwrap();
        assert_eq!(
            disk_after.auth_token.as_deref(),
            Some("desktop-secret-token")
        );
        assert_eq!(disk_after.chunk_secs, 60);

        let live_status = runtime.status_snapshot();
        assert!(live_status.server_configured);
        assert_eq!(live_status.audio_codec, AudioCodec::OggOpus);
        assert!(live_status.ipc_listening);

        runtime.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }
}
