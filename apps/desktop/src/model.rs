use crate::i18n::{IdentifierSetKind, Locale};
use crate::platform::InstalledApp;
use heard_recorder::cli::{
    BlacklistDelta, ConfigPatch, MAX_BLACKLIST_ENTRY_BYTES, MAX_CHUNK_SECS, MAX_PREROLL_SECS,
    RecorderConfig, SettingsSaveDelta, WhitelistDelta, credential_fingerprint,
};
use heard_recorder::detect::rules::{
    BUILTIN_BLACKLIST_ENTRIES, BUILTIN_MEETING_APPS, BlacklistConfig, BlacklistMatchKind,
    BuiltinBlacklistEntry, BuiltinMeetingAppSpec, DEFAULT_ENTERTAINMENT_BLACKLIST, DetectorConfig,
    MAX_WHITELIST_TRIGGER_HOLD_SECS, classify_meeting_app, normalize_process_identifier,
};
use heard_recorder::runtime::{
    ActiveAudioAppSnapshot, ConfigApplyWarning, OutboxFlushSnapshot, PlatformAlert,
    PlatformAlertKind, RuntimeStatusSnapshot,
};
use heard_recorder::uploader::{
    ConnectionCheckStatus, LocalInferControlOutcome, LocalInferNodeStatus, LocalInferRuntimeParams,
    ServerConnectionReport, ServerOpsOutcome, ServerOpsReport, ServerOpsStatus,
};
use std::collections::BTreeSet;
use std::fmt;
use std::time::{Duration, Instant};

pub const TRAY_RED_HEX: u32 = 0xdc4437;
pub const TRAY_AMBER_HEX: u32 = 0xd97706;
pub const DEFAULT_PREROLL_PLACEHOLDER: &str = "0";
pub const DEFAULT_END_GRACE_PLACEHOLDER: &str = "15";
pub const DEFAULT_WHITELIST_HOLD_PLACEHOLDER: &str = "1";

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
/// Used to build minimal `SettingsSaveDelta` patches and detect concurrent credential edits.
#[derive(Debug, Clone, PartialEq)]
pub struct SettingsBaseline {
    pub disk_server_url: Option<String>,
    pub disk_auth_token_configured: bool,
    pub disk_credential_fingerprint: String,
    pub retain_uploaded: bool,
    pub auto_detect: bool,
    pub preroll_secs: u32,
    pub end_grace_secs: f64,
    pub chunk_secs: u32,
    pub use_default_blacklist: bool,
    pub disabled_builtin_blacklist: Vec<String>,
    pub custom_blacklist: Vec<String>,
    pub use_builtin_meeting_apps: bool,
    pub disabled_builtin_meeting_apps: Vec<String>,
    pub meeting_whitelist: Vec<String>,
    pub whitelist_trigger_hold_secs: u64,
    pub capture_meeting_window_title: bool,
    pub load_error: Option<String>,
}

impl SettingsBaseline {
    pub fn from_config(cfg: &RecorderConfig) -> Self {
        let mut normalized = cfg.clone();
        normalized.normalize();
        let disk_credential_fingerprint = credential_fingerprint(&normalized);
        Self {
            disk_server_url: normalized.server_url.clone(),
            disk_auth_token_configured: normalized
                .auth_token
                .as_deref()
                .is_some_and(|t| !t.trim().is_empty()),
            disk_credential_fingerprint,
            retain_uploaded: normalized.retain_uploaded,
            auto_detect: normalized.auto_detect,
            preroll_secs: normalized.preroll_secs,
            end_grace_secs: normalized.end_grace_secs,
            chunk_secs: normalized.chunk_secs,
            use_default_blacklist: normalized.use_default_blacklist,
            disabled_builtin_blacklist: normalized.disabled_builtin_blacklist,
            custom_blacklist: normalized.custom_blacklist,
            use_builtin_meeting_apps: normalized.use_builtin_meeting_apps,
            disabled_builtin_meeting_apps: normalized.disabled_builtin_meeting_apps,
            meeting_whitelist: normalized.meeting_whitelist,
            whitelist_trigger_hold_secs: normalized.whitelist_trigger_hold_secs,
            capture_meeting_window_title: normalized.capture_meeting_window_title,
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

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct FieldErrors {
    pub preroll_secs: Option<String>,
    pub chunk_secs: Option<String>,
    pub end_grace_secs: Option<String>,
    pub whitelist_hold_secs: Option<String>,
}

impl FieldErrors {
    /// The first error prefixed with its field's label, for the footer where no field is visible.
    pub fn first_labeled(&self, locale: Locale) -> Option<String> {
        let t = locale.t();
        [
            (t.preroll_secs, &self.preroll_secs),
            (t.end_grace_secs, &self.end_grace_secs),
            (t.whitelist_hold_secs, &self.whitelist_hold_secs),
            (t.chunk_secs, &self.chunk_secs),
        ]
        .into_iter()
        .find_map(|(label, err)| {
            err.as_ref().map(|msg| match locale {
                Locale::ZhCn => format!("{label}：{msg}"),
                Locale::En => format!("{label}: {msg}"),
            })
        })
    }

    pub fn count(&self) -> usize {
        [
            &self.preroll_secs,
            &self.chunk_secs,
            &self.end_grace_secs,
            &self.whitelist_hold_secs,
        ]
        .iter()
        .filter(|e| e.is_some())
        .count()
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
    pub preroll_secs: String,
    pub end_grace_secs: String,
    pub chunk_secs: String,
    pub use_default_blacklist: bool,
    pub disabled_builtin_blacklist: Vec<String>,
    pub custom_blacklist: Vec<String>,
    pub blacklist_input: String,
    pub use_builtin_meeting_apps: bool,
    pub disabled_builtin_meeting_apps: Vec<String>,
    pub meeting_whitelist: Vec<String>,
    pub whitelist_trigger_hold_secs: String,
    pub whitelist_input: String,
    pub capture_meeting_window_title: bool,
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
            .field("preroll_secs", &self.preroll_secs)
            .field("end_grace_secs", &self.end_grace_secs)
            .field("chunk_secs", &self.chunk_secs)
            .field("use_default_blacklist", &self.use_default_blacklist)
            .field(
                "disabled_builtin_blacklist",
                &self.disabled_builtin_blacklist,
            )
            .field("custom_blacklist", &self.custom_blacklist)
            .field("blacklist_input", &self.blacklist_input)
            .field("use_builtin_meeting_apps", &self.use_builtin_meeting_apps)
            .field(
                "disabled_builtin_meeting_apps",
                &self.disabled_builtin_meeting_apps,
            )
            .field("meeting_whitelist", &self.meeting_whitelist)
            .field(
                "whitelist_trigger_hold_secs",
                &self.whitelist_trigger_hold_secs,
            )
            .field("whitelist_input", &self.whitelist_input)
            .field(
                "capture_meeting_window_title",
                &self.capture_meeting_window_title,
            )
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
            preroll_secs: normalized.preroll_secs.to_string(),
            end_grace_secs: format_grace_secs(normalized.end_grace_secs),
            chunk_secs: normalized.chunk_secs.to_string(),
            use_default_blacklist: normalized.use_default_blacklist,
            disabled_builtin_blacklist: normalized.disabled_builtin_blacklist,
            custom_blacklist: normalized.custom_blacklist,
            blacklist_input: String::new(),
            use_builtin_meeting_apps: normalized.use_builtin_meeting_apps,
            disabled_builtin_meeting_apps: normalized.disabled_builtin_meeting_apps,
            meeting_whitelist: normalized.meeting_whitelist,
            whitelist_trigger_hold_secs: normalized.whitelist_trigger_hold_secs.to_string(),
            whitelist_input: String::new(),
            capture_meeting_window_title: normalized.capture_meeting_window_title,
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

    pub fn token_status_label(&self, override_active: bool, locale: Locale) -> &'static str {
        self.token_status_label_with_loopback(override_active, false, locale)
    }

    pub fn token_status_label_with_loopback(
        &self,
        override_active: bool,
        loopback_discovered: bool,
        locale: Locale,
    ) -> &'static str {
        match self.token_action() {
            TokenEditAction::SetNew(_) => locale.token_status_label_with_loopback(
                true,
                false,
                self.auth_token_configured,
                override_active,
                loopback_discovered,
            ),
            TokenEditAction::ClearExplicitly => locale.token_status_label_with_loopback(
                false,
                true,
                self.auth_token_configured,
                override_active,
                loopback_discovered,
            ),
            TokenEditAction::KeepExisting => locale.token_status_label_with_loopback(
                false,
                false,
                self.auth_token_configured,
                override_active,
                loopback_discovered,
            ),
        }
    }

    pub fn default_blacklist_count() -> usize {
        DEFAULT_ENTERTAINMENT_BLACKLIST.len()
    }

    pub fn builtin_meeting_count() -> usize {
        BUILTIN_MEETING_APPS.len()
    }

    pub fn is_builtin_blacklist_enabled(&self, identifier: &str) -> bool {
        let norm = normalize_process_identifier(identifier);
        self.use_default_blacklist && !self.disabled_builtin_blacklist.contains(&norm)
    }

    pub fn active_builtin_blacklist_count(&self) -> usize {
        if !self.use_default_blacklist {
            return 0;
        }
        DEFAULT_ENTERTAINMENT_BLACKLIST
            .iter()
            .filter(|&&id| !self.disabled_builtin_blacklist.iter().any(|d| d == id))
            .count()
    }

    pub fn is_builtin_meeting_enabled(&self, key: &str) -> bool {
        let norm = normalize_process_identifier(key);
        self.use_builtin_meeting_apps && !self.disabled_builtin_meeting_apps.contains(&norm)
    }

    pub fn to_blacklist_config(&self) -> BlacklistConfig {
        BlacklistConfig::with_disabled_builtins(
            self.use_default_blacklist,
            self.disabled_builtin_blacklist.iter().cloned(),
            self.custom_blacklist.iter().cloned(),
        )
    }

    pub fn to_detector_config(&self, blacklist: BlacklistConfig) -> DetectorConfig {
        DetectorConfig {
            use_builtin_meeting_apps: self.use_builtin_meeting_apps,
            disabled_builtin_meeting_apps: self
                .disabled_builtin_meeting_apps
                .iter()
                .cloned()
                .collect(),
            custom_meeting_whitelist: self.meeting_whitelist.clone(),
            excluded_blacklist: blacklist,
            ..DetectorConfig::default()
        }
    }

    pub fn active_builtin_meeting_count(&self) -> usize {
        if !self.use_builtin_meeting_apps {
            return 0;
        }
        BUILTIN_MEETING_APPS
            .iter()
            .filter(|spec| !self.disabled_builtin_meeting_apps.iter().any(|d| d == spec.key))
            .count()
    }

    pub fn add_blacklist_identifier(
        &mut self,
        raw: &str,
        locale: Locale,
    ) -> Result<Option<String>, String> {
        let norm = normalize_process_identifier(raw);
        if norm.is_empty() {
            return Err(locale.t().feedback_enter_blacklist_id.to_owned());
        }
        if norm.len() > MAX_BLACKLIST_ENTRY_BYTES {
            return Err(locale.fmt_entry_exceeds_max_bytes(false, MAX_BLACKLIST_ENTRY_BYTES));
        }
        let mut set: BTreeSet<String> = self.custom_blacklist.iter().cloned().collect();
        let inserted = set.insert(norm.clone());
        self.custom_blacklist = set.into_iter().collect();
        if inserted { Ok(Some(norm)) } else { Ok(None) }
    }

    pub fn add_blacklist_entry(&mut self, locale: Locale) -> Result<Option<String>, String> {
        let raw = self.blacklist_input.clone();
        let res = self.add_blacklist_identifier(&raw, locale)?;
        self.blacklist_input.clear();
        Ok(res)
    }

    pub fn remove_blacklist_entry(&mut self, app: &str) -> bool {
        let norm = normalize_process_identifier(app);
        let before = self.custom_blacklist.len();
        self.custom_blacklist.retain(|item| item != &norm);
        self.custom_blacklist.len() != before
    }

    pub fn add_whitelist_identifier(
        &mut self,
        raw: &str,
        locale: Locale,
    ) -> Result<Option<String>, String> {
        let norm = normalize_process_identifier(raw);
        if norm.is_empty() {
            return Err(locale.t().feedback_enter_whitelist_id.to_owned());
        }
        if norm.len() > MAX_BLACKLIST_ENTRY_BYTES {
            return Err(locale.fmt_entry_exceeds_max_bytes(true, MAX_BLACKLIST_ENTRY_BYTES));
        }
        let mut set: BTreeSet<String> = self.meeting_whitelist.iter().cloned().collect();
        let inserted = set.insert(norm.clone());
        self.meeting_whitelist = set.into_iter().collect();
        if inserted { Ok(Some(norm)) } else { Ok(None) }
    }

    pub fn add_whitelist_entry(&mut self, locale: Locale) -> Result<Option<String>, String> {
        let raw = self.whitelist_input.clone();
        let res = self.add_whitelist_identifier(&raw, locale)?;
        self.whitelist_input.clear();
        Ok(res)
    }

    pub fn remove_whitelist_entry(&mut self, app: &str) -> bool {
        let norm = normalize_process_identifier(app);
        let before = self.meeting_whitelist.len();
        self.meeting_whitelist.retain(|item| item != &norm);
        self.meeting_whitelist.len() != before
    }

    /// Computes a minimal validated `SettingsSaveDelta` against `baseline` so untouched fields
    /// (including externally modified credentials or startup CLI/env overrides) are never clobbered.
    fn parse_preroll_secs(&self, locale: Locale) -> Result<u32, String> {
        self.preroll_secs
            .trim()
            .parse::<u32>()
            .ok()
            .filter(|v| *v <= MAX_PREROLL_SECS)
            .ok_or_else(|| locale.t().err_preroll_range.to_owned())
    }

    fn parse_chunk_secs(&self, locale: Locale) -> Result<u32, String> {
        match self.chunk_secs.trim().parse::<u32>() {
            Ok(v) if v > MAX_CHUNK_SECS => Err(locale.fmt_chunk_secs_range(MAX_CHUNK_SECS)),
            Ok(v) if v > 0 => Ok(v),
            _ if self.chunk_secs.trim().parse::<u64>().is_ok_and(|v| v > 0) => {
                Err(locale.fmt_chunk_secs_range(MAX_CHUNK_SECS))
            }
            _ => Err(locale.t().err_chunk_secs_positive.to_owned()),
        }
    }

    fn parse_end_grace_secs(&self, locale: Locale) -> Result<f64, String> {
        self.end_grace_secs
            .trim()
            .parse::<f64>()
            .ok()
            .filter(|v| {
                v.is_finite()
                    && *v > 0.0
                    && Duration::try_from_secs_f64(*v)
                        .ok()
                        .and_then(|dur| Instant::now().checked_add(dur))
                        .is_some()
            })
            .ok_or_else(|| locale.t().err_end_grace_positive.to_owned())
    }

    fn parse_whitelist_hold_secs(&self, locale: Locale) -> Result<u64, String> {
        self.whitelist_trigger_hold_secs
            .trim()
            .parse::<u64>()
            .ok()
            .filter(|v| *v <= MAX_WHITELIST_TRIGGER_HOLD_SECS)
            .ok_or_else(|| locale.fmt_whitelist_hold_range(MAX_WHITELIST_TRIGGER_HOLD_SECS))
    }

    /// Per-field validation messages for the numeric recording parameters, shown live under
    /// each input so a fixed value clears its own error immediately.
    pub fn field_errors(&self, locale: Locale) -> FieldErrors {
        FieldErrors {
            preroll_secs: self.parse_preroll_secs(locale).err(),
            chunk_secs: self.parse_chunk_secs(locale).err(),
            end_grace_secs: self.parse_end_grace_secs(locale).err(),
            whitelist_hold_secs: self.parse_whitelist_hold_secs(locale).err(),
        }
    }

    pub fn build_save_delta(
        &self,
        baseline: &SettingsBaseline,
        locale: Locale,
    ) -> Result<SettingsSaveDelta, String> {
        if let Some(ref err) = baseline.load_error {
            return Err(locale.fmt_cannot_save_load_error(err));
        }

        let errors = self.field_errors(locale);
        match errors.count() {
            0 => {}
            1 => return Err(errors.first_labeled(locale).unwrap_or_default()),
            n => return Err(locale.fmt_field_errors_summary(n)),
        }
        let preroll_secs = self.parse_preroll_secs(locale)?;
        let chunk_secs = self.parse_chunk_secs(locale)?;
        let end_grace_secs = self.parse_end_grace_secs(locale)?;
        let whitelist_trigger_hold_secs = self.parse_whitelist_hold_secs(locale)?;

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
            (None, baseline.disk_server_url.is_some())
        };

        let (auth_token, clear_auth_token) = if clear_server_url {
            match self.token_action() {
                TokenEditAction::SetNew(_) => {
                    return Err(locale.t().err_new_token_while_clearing_url.to_owned());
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

        let grace_changed = self.end_grace_secs.trim() != format_grace_secs(baseline.end_grace_secs)
            && end_grace_secs.to_bits() != baseline.end_grace_secs.to_bits();

        let patch = ConfigPatch {
            server_url,
            clear_server_url,
            auth_token,
            clear_auth_token,
            retain_uploaded: (self.retain_uploaded != baseline.retain_uploaded)
                .then_some(self.retain_uploaded),
            auto_detect: (self.auto_detect != baseline.auto_detect).then_some(self.auto_detect),
            preroll_secs: (preroll_secs != baseline.preroll_secs).then_some(preroll_secs),
            end_grace_secs: grace_changed.then_some(end_grace_secs),
            chunk_secs: (chunk_secs != baseline.chunk_secs).then_some(chunk_secs),
            use_builtin_meeting_apps: None,
            whitelist_trigger_hold_secs: (whitelist_trigger_hold_secs
                != baseline.whitelist_trigger_hold_secs)
                .then_some(whitelist_trigger_hold_secs),
            capture_meeting_window_title: (self.capture_meeting_window_title
                != baseline.capture_meeting_window_title)
                .then_some(self.capture_meeting_window_title),
        };
        patch.validate().map_err(|e| e.to_string())?;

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
            use_default_blacklist: baseline.use_default_blacklist,
            disabled_builtin_blacklist: baseline.disabled_builtin_blacklist.clone(),
            custom_blacklist: baseline.custom_blacklist.clone(),
            use_builtin_meeting_apps: baseline.use_builtin_meeting_apps,
            disabled_builtin_meeting_apps: baseline.disabled_builtin_meeting_apps.clone(),
            meeting_whitelist: baseline.meeting_whitelist.clone(),
            whitelist_trigger_hold_secs: baseline.whitelist_trigger_hold_secs,
            capture_meeting_window_title: baseline.capture_meeting_window_title,
        };
        preview.apply_patch(&patch).map_err(|e| {
            let msg = e.to_string();
            if msg.contains("refusing to reuse existing auth_token") {
                locale.t().err_reuse_token_on_url_change.to_owned()
            } else {
                msg
            }
        })?;

        let bl = diff_identifier_set(
            &baseline.custom_blacklist,
            &self.custom_blacklist,
            IdentifierSetKind::Blacklist,
            locale,
        )?;
        let bl_dis = diff_identifier_set(
            &baseline.disabled_builtin_blacklist,
            &self.disabled_builtin_blacklist,
            IdentifierSetKind::DisabledBuiltinBlacklist,
            locale,
        )?;
        let use_default_blacklist = (self.use_default_blacklist != baseline.use_default_blacklist)
            .then_some(self.use_default_blacklist);

        let wl = diff_identifier_set(
            &baseline.meeting_whitelist,
            &self.meeting_whitelist,
            IdentifierSetKind::Whitelist,
            locale,
        )?;
        let wl_dis = diff_identifier_set(
            &baseline.disabled_builtin_meeting_apps,
            &self.disabled_builtin_meeting_apps,
            IdentifierSetKind::DisabledBuiltinMeetingApp,
            locale,
        )?;
        let use_builtin_meeting_apps = (self.use_builtin_meeting_apps
            != baseline.use_builtin_meeting_apps)
            .then_some(self.use_builtin_meeting_apps);

        preview.use_default_blacklist = self.use_default_blacklist;
        preview.custom_blacklist = bl.next;
        preview.disabled_builtin_blacklist = bl_dis.next;
        preview.use_builtin_meeting_apps = self.use_builtin_meeting_apps;
        preview.meeting_whitelist = wl.next;
        preview.disabled_builtin_meeting_apps = wl_dis.next;
        preview.normalize();
        preview.validate().map_err(|e| e.to_string())?;

        Ok(SettingsSaveDelta {
            patch,
            blacklist: BlacklistDelta {
                added_apps: bl.added,
                removed_apps: bl.removed,
                use_default_blacklist,
                disabled_builtin_added: bl_dis.added,
                disabled_builtin_removed: bl_dis.removed,
            },
            whitelist: WhitelistDelta {
                use_builtin_meeting_apps,
                added_apps: wl.added,
                removed_apps: wl.removed,
                disabled_builtin_added: wl_dis.added,
                disabled_builtin_removed: wl_dis.removed,
            },
            expected_credential_fingerprint: Some(baseline.disk_credential_fingerprint.clone()),
        })
    }

    pub fn is_dirty(&self, baseline: &SettingsBaseline) -> bool {
        let base_url = baseline.disk_server_url.as_deref().unwrap_or("");
        self.server_url.trim() != base_url.trim()
            || !self.auth_token_input.trim().is_empty()
            || self.clear_auth_token
            || self.retain_uploaded != baseline.retain_uploaded
            || self.auto_detect != baseline.auto_detect
            || self.preroll_secs.trim() != baseline.preroll_secs.to_string()
            || self.end_grace_secs.trim() != format_grace_secs(baseline.end_grace_secs)
            || self.chunk_secs.trim() != baseline.chunk_secs.to_string()
            || self.use_default_blacklist != baseline.use_default_blacklist
            || self.disabled_builtin_blacklist != baseline.disabled_builtin_blacklist
            || self.custom_blacklist != baseline.custom_blacklist
            || self.use_builtin_meeting_apps != baseline.use_builtin_meeting_apps
            || self.disabled_builtin_meeting_apps != baseline.disabled_builtin_meeting_apps
            || self.meeting_whitelist != baseline.meeting_whitelist
            || self.whitelist_trigger_hold_secs.trim()
                != baseline.whitelist_trigger_hold_secs.to_string()
            || self.capture_meeting_window_title != baseline.capture_meeting_window_title
    }
}

struct IdentifierSetDiff {
    added: Vec<String>,
    removed: Vec<String>,
    next: Vec<String>,
}

fn diff_identifier_set(
    baseline: &[String],
    next: &[String],
    kind: IdentifierSetKind,
    locale: Locale,
) -> Result<IdentifierSetDiff, String> {
    let base_set: BTreeSet<String> = baseline.iter().cloned().collect();
    let next_set: BTreeSet<String> = next
        .iter()
        .map(|s| normalize_process_identifier(s))
        .filter(|s| !s.is_empty())
        .collect();
    for app in &next_set {
        if app.len() > MAX_BLACKLIST_ENTRY_BYTES {
            return Err(locale.fmt_diff_entry_exceeds_max_bytes(kind, MAX_BLACKLIST_ENTRY_BYTES));
        }
    }
    let added: Vec<String> = next_set.difference(&base_set).cloned().collect();
    let removed: Vec<String> = base_set.difference(&next_set).cloned().collect();
    Ok(IdentifierSetDiff {
        added,
        removed,
        next: next_set.into_iter().collect(),
    })
}

/// Lossless display formatting for `end_grace_secs`: integers omit `.0`, while non-integers
/// preserve full `f64` round-trip precision so untouched fields never appear dirty or drift.
fn format_grace_secs(val: f64) -> String {
    if val.fract() == 0.0 {
        format!("{val:.0}")
    } else {
        format!("{val}")
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct FieldRevisions {
    pub server_url: u64,
    pub auth_token: u64,
    pub retain_uploaded: u64,
    pub auto_detect: u64,
    pub preroll_secs: u64,
    pub end_grace_secs: u64,
    pub chunk_secs: u64,
    pub use_default_blacklist: u64,
    pub custom_blacklist: u64,
    pub disabled_builtin_blacklist: u64,
    pub use_builtin_meeting_apps: u64,
    pub disabled_builtin_meeting_apps: u64,
    pub meeting_whitelist: u64,
    pub whitelist_trigger_hold_secs: u64,
    pub capture_meeting_window_title: u64,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
struct SetEditJournal {
    bl_added: BTreeSet<String>,
    bl_removed: BTreeSet<String>,
    bl_dis_added: BTreeSet<String>,
    bl_dis_removed: BTreeSet<String>,
    wl_added: BTreeSet<String>,
    wl_removed: BTreeSet<String>,
    wl_dis_added: BTreeSet<String>,
    wl_dis_removed: BTreeSet<String>,
}

impl SetEditJournal {
    fn clear(&mut self) {
        self.bl_added.clear();
        self.bl_removed.clear();
        self.bl_dis_added.clear();
        self.bl_dis_removed.clear();
        self.wl_added.clear();
        self.wl_removed.clear();
        self.wl_dis_added.clear();
        self.wl_dis_removed.clear();
    }

    fn record_bl_added(&mut self, app: &str) {
        self.bl_removed.remove(app);
        self.bl_added.insert(app.to_owned());
    }

    fn record_bl_removed(&mut self, app: &str) {
        self.bl_added.remove(app);
        self.bl_removed.insert(app.to_owned());
    }

    fn record_bl_dis_added(&mut self, app: &str) {
        self.bl_dis_removed.remove(app);
        self.bl_dis_added.insert(app.to_owned());
    }

    fn record_bl_dis_removed(&mut self, app: &str) {
        self.bl_dis_added.remove(app);
        self.bl_dis_removed.insert(app.to_owned());
    }

    fn record_wl_added(&mut self, app: &str) {
        self.wl_removed.remove(app);
        self.wl_added.insert(app.to_owned());
    }

    fn record_wl_removed(&mut self, app: &str) {
        self.wl_added.remove(app);
        self.wl_removed.insert(app.to_owned());
    }

    fn record_wl_dis_added(&mut self, key: &str) {
        self.wl_dis_removed.remove(key);
        self.wl_dis_added.insert(key.to_owned());
    }

    fn record_wl_dis_removed(&mut self, key: &str) {
        self.wl_dis_added.remove(key);
        self.wl_dis_removed.insert(key.to_owned());
    }

    fn replay_onto(&self, draft: &mut SettingsDraft) {
        replay_set_edits(&mut draft.custom_blacklist, &self.bl_added, &self.bl_removed);
        replay_set_edits(
            &mut draft.disabled_builtin_blacklist,
            &self.bl_dis_added,
            &self.bl_dis_removed,
        );
        replay_set_edits(&mut draft.meeting_whitelist, &self.wl_added, &self.wl_removed);
        replay_set_edits(
            &mut draft.disabled_builtin_meeting_apps,
            &self.wl_dis_added,
            &self.wl_dis_removed,
        );
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct PendingSave {
    seq: u64,
    submitted_revs: FieldRevisions,
    post_submit_sets: SetEditJournal,
    expected_post_commit_credential_fp: String,
}

impl PendingSave {
    fn new(
        seq: u64,
        submitted_revs: FieldRevisions,
        expected_post_commit_credential_fp: String,
    ) -> Self {
        Self {
            seq,
            submitted_revs,
            post_submit_sets: SetEditJournal::default(),
            expected_post_commit_credential_fp,
        }
    }

    fn has_post_submit_edits(&self, current: &FieldRevisions) -> bool {
        self.submitted_revs != *current
    }

    fn reset_post_submit_tracking(&mut self, current_revs: FieldRevisions) {
        self.submitted_revs = current_revs;
        self.post_submit_sets.clear();
    }
}

#[derive(Debug, Clone, PartialEq)]
struct QueuedSave {
    locale: Locale,
    submitted_revs: FieldRevisions,
    frozen_draft: SettingsDraft,
    queued_sets: SetEditJournal,
    post_queue_sets: SetEditJournal,
}

#[derive(Debug, Clone, PartialEq)]
enum SavePipeline {
    Idle,
    InFlight {
        active: Box<PendingSave>,
        queued: Option<Box<QueuedSave>>,
    },
}

#[derive(Debug, Clone, PartialEq)]
pub enum SaveRequest {
    NothingToSave,
    AlreadyInFlight,
    Queued,
    Dispatch {
        seq: u64,
        delta: Box<SettingsSaveDelta>,
    },
}

#[derive(Debug, Clone, PartialEq)]
pub enum SaveDoneOutcome {
    Ignored,
    Idle,
    DispatchNext {
        seq: u64,
        delta: Box<SettingsSaveDelta>,
        locale: Locale,
    },
    QueuedValidationFailed {
        error: String,
        has_field_errors: bool,
    },
    ReceiptReloadFailed {
        error: String,
        had_queued_save: bool,
    },
}

pub fn merge_config_apply_warnings(
    carried: &mut Vec<ConfigApplyWarning>,
    incoming: &[ConfigApplyWarning],
) {
    for warning in incoming {
        if !carried.contains(warning) {
            carried.push(warning.clone());
        }
    }
}

fn expected_post_commit_credential_fingerprint(
    baseline_url: Option<&str>,
    baseline_has_token: bool,
    baseline_fp: &str,
    delta: &SettingsSaveDelta,
) -> String {
    if !delta.touches_credentials() {
        return baseline_fp.to_owned();
    }
    if delta.patch.clear_server_url {
        return credential_fingerprint(&RecorderConfig {
            server_url: None,
            auth_token: None,
            ..RecorderConfig::default()
        });
    }
    let next_url = delta
        .patch
        .server_url
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .or_else(|| baseline_url.map(str::to_owned));
    if delta.patch.clear_auth_token {
        return credential_fingerprint(&RecorderConfig {
            server_url: next_url,
            auth_token: None,
            ..RecorderConfig::default()
        });
    }
    if let Some(ref token) = delta.patch.auth_token {
        return credential_fingerprint(&RecorderConfig {
            server_url: next_url,
            auth_token: Some(token.trim().to_owned()),
            ..RecorderConfig::default()
        });
    }
    if baseline_has_token {
        baseline_fp.to_owned()
    } else {
        credential_fingerprint(&RecorderConfig {
            server_url: next_url,
            auth_token: None,
            ..RecorderConfig::default()
        })
    }
}

fn replay_scalar_edits(
    target: &mut SettingsDraft,
    source: &SettingsDraft,
    from_revs: &FieldRevisions,
    to_revs: &FieldRevisions,
    include_ephemeral_token: bool,
) {
    if to_revs.server_url != from_revs.server_url {
        target.server_url = source.server_url.clone();
    }
    if include_ephemeral_token && to_revs.auth_token != from_revs.auth_token {
        target.auth_token_input = source.auth_token_input.clone();
        target.clear_auth_token = source.clear_auth_token;
    }
    if to_revs.retain_uploaded != from_revs.retain_uploaded {
        target.retain_uploaded = source.retain_uploaded;
    }
    if to_revs.auto_detect != from_revs.auto_detect {
        target.auto_detect = source.auto_detect;
    }
    if to_revs.preroll_secs != from_revs.preroll_secs {
        target.preroll_secs = source.preroll_secs.clone();
    }
    if to_revs.end_grace_secs != from_revs.end_grace_secs {
        target.end_grace_secs = source.end_grace_secs.clone();
    }
    if to_revs.chunk_secs != from_revs.chunk_secs {
        target.chunk_secs = source.chunk_secs.clone();
    }
    if to_revs.use_default_blacklist != from_revs.use_default_blacklist {
        target.use_default_blacklist = source.use_default_blacklist;
    }
    if to_revs.use_builtin_meeting_apps != from_revs.use_builtin_meeting_apps {
        target.use_builtin_meeting_apps = source.use_builtin_meeting_apps;
    }
    if to_revs.whitelist_trigger_hold_secs != from_revs.whitelist_trigger_hold_secs {
        target.whitelist_trigger_hold_secs = source.whitelist_trigger_hold_secs.clone();
    }
    if to_revs.capture_meeting_window_title != from_revs.capture_meeting_window_title {
        target.capture_meeting_window_title = source.capture_meeting_window_title;
    }
}

/// Manages the Settings baseline, editable draft, per-field revision counters, and serialized
/// single-flight save queue so follow-up saves always recompute deltas against committed disk state.
#[derive(Debug, Clone, PartialEq)]
pub struct SettingsFormState {
    pub baseline: SettingsBaseline,
    pub draft: SettingsDraft,
    revs: FieldRevisions,
    save_pipeline: SavePipeline,
    next_save_seq: u64,
    applied_save_seq: u64,
}

impl SettingsFormState {
    pub fn from_load_result(res: anyhow::Result<RecorderConfig>) -> Self {
        let (baseline, draft) = SettingsBaseline::from_load_result(res);
        Self {
            baseline,
            draft,
            revs: FieldRevisions::default(),
            save_pipeline: SavePipeline::Idle,
            next_save_seq: 0,
            applied_save_seq: 0,
        }
    }

    pub fn reload_from_disk(&mut self, res: anyhow::Result<RecorderConfig>) {
        let (baseline, draft) = SettingsBaseline::from_load_result(res);
        self.baseline = baseline;
        self.draft = draft;
        match &mut self.save_pipeline {
            SavePipeline::Idle => {
                self.applied_save_seq = self.next_save_seq;
            }
            SavePipeline::InFlight { active, queued } => {
                *queued = None;
                active.reset_post_submit_tracking(self.revs.clone());
            }
        }
    }

    pub fn is_dirty(&self) -> bool {
        self.draft.is_dirty(&self.baseline) || self.has_post_submit_edits()
    }

    pub fn is_save_in_flight(&self) -> bool {
        matches!(self.save_pipeline, SavePipeline::InFlight { .. })
    }

    pub fn has_queued_save(&self) -> bool {
        matches!(
            self.save_pipeline,
            SavePipeline::InFlight {
                queued: Some(_),
                ..
            }
        )
    }

    pub fn has_post_submit_edits(&self) -> bool {
        matches!(
            &self.save_pipeline,
            SavePipeline::InFlight { active, .. } if active.has_post_submit_edits(&self.revs)
        )
    }

    pub fn can_save(&self) -> bool {
        match &self.save_pipeline {
            SavePipeline::Idle => self.draft.is_dirty(&self.baseline),
            SavePipeline::InFlight {
                active,
                queued: None,
            } => active.has_post_submit_edits(&self.revs),
            SavePipeline::InFlight {
                queued: Some(q), ..
            } => self.revs != q.submitted_revs,
        }
    }

    fn record_set_journal(&mut self, mut apply: impl FnMut(&mut SetEditJournal)) {
        if let SavePipeline::InFlight { active, queued } = &mut self.save_pipeline {
            apply(&mut active.post_submit_sets);
            if let Some(q) = queued {
                apply(&mut q.post_queue_sets);
            }
        }
    }

    pub fn sync_auto_detect(&mut self, enabled: bool) {
        self.baseline.auto_detect = enabled;
        self.draft.auto_detect = enabled;
    }

    pub fn edit_server_url(&mut self, next: String) {
        self.draft.server_url = next;
        self.revs.server_url = self.revs.server_url.wrapping_add(1);
    }

    pub fn edit_auth_token_input(&mut self, next: String) {
        let has_token = !next.trim().is_empty();
        self.draft.auth_token_input = next;
        if has_token {
            self.draft.clear_auth_token = false;
        }
        self.revs.auth_token = self.revs.auth_token.wrapping_add(1);
    }

    pub fn toggle_clear_auth_token(&mut self) {
        self.draft.clear_auth_token = !self.draft.clear_auth_token;
        self.revs.auth_token = self.revs.auth_token.wrapping_add(1);
    }

    pub fn clear_ephemeral_token_edits(&mut self) {
        self.draft.auth_token_input.clear();
        self.draft.clear_auth_token = false;
    }

    pub fn edit_retain_uploaded(&mut self, next: bool) {
        self.draft.retain_uploaded = next;
        self.revs.retain_uploaded = self.revs.retain_uploaded.wrapping_add(1);
    }

    pub fn edit_auto_detect(&mut self, next: bool) {
        self.draft.auto_detect = next;
        self.revs.auto_detect = self.revs.auto_detect.wrapping_add(1);
    }

    pub fn edit_preroll_secs(&mut self, next: String) {
        self.draft.preroll_secs = next;
        self.revs.preroll_secs = self.revs.preroll_secs.wrapping_add(1);
    }

    pub fn edit_end_grace_secs(&mut self, next: String) {
        self.draft.end_grace_secs = next;
        self.revs.end_grace_secs = self.revs.end_grace_secs.wrapping_add(1);
    }

    pub fn edit_chunk_secs(&mut self, next: String) {
        self.draft.chunk_secs = next;
        self.revs.chunk_secs = self.revs.chunk_secs.wrapping_add(1);
    }

    pub fn edit_use_default_blacklist(&mut self, next: bool) {
        self.draft.use_default_blacklist = next;
        self.revs.use_default_blacklist = self.revs.use_default_blacklist.wrapping_add(1);
    }

    pub fn edit_blacklist_input(&mut self, next: String) {
        self.draft.blacklist_input = next;
    }

    pub fn edit_use_builtin_meeting_apps(&mut self, next: bool) {
        self.draft.use_builtin_meeting_apps = next;
        self.revs.use_builtin_meeting_apps = self.revs.use_builtin_meeting_apps.wrapping_add(1);
    }

    pub fn edit_whitelist_trigger_hold_secs(&mut self, next: String) {
        self.draft.whitelist_trigger_hold_secs = next;
        self.revs.whitelist_trigger_hold_secs =
            self.revs.whitelist_trigger_hold_secs.wrapping_add(1);
    }

    pub fn edit_whitelist_input(&mut self, next: String) {
        self.draft.whitelist_input = next;
    }

    pub fn edit_capture_meeting_window_title(&mut self, next: bool) {
        self.draft.capture_meeting_window_title = next;
        self.revs.capture_meeting_window_title =
            self.revs.capture_meeting_window_title.wrapping_add(1);
    }

    /// Merges externally modified non-credential fields from `config.json` while the Settings
    /// window is open, preserving any unsaved user edits on individual fields and never touching
    /// or leaking credential fields (`server_url`, `auth_token_input`, `clear_auth_token`, or
    /// `disk_credential_fingerprint`). Returns `true` if any visible non-credential field changed.
    pub fn merge_external_non_credential_reload(
        &mut self,
        res: anyhow::Result<RecorderConfig>,
    ) -> bool {
        if self.is_save_in_flight() {
            return false;
        }
        let Ok(cfg) = res else {
            return false;
        };
        let next_base = SettingsBaseline::from_config(&cfg);
        let next_draft = SettingsDraft::from_config(&cfg);
        let mut changed = false;

        macro_rules! merge_eq_field {
            ($field:ident) => {
                if self.baseline.$field != next_base.$field {
                    let user_dirty = self.draft.$field != self.baseline.$field;
                    self.baseline.$field = next_base.$field.clone();
                    if !user_dirty {
                        self.draft.$field = next_draft.$field.clone();
                        changed = true;
                    }
                }
            };
        }

        macro_rules! merge_str_field {
            ($field:ident, $base_str:expr) => {
                if self.baseline.$field != next_base.$field {
                    let user_dirty = self.draft.$field.trim() != $base_str;
                    self.baseline.$field = next_base.$field;
                    if !user_dirty {
                        self.draft.$field = next_draft.$field.clone();
                        changed = true;
                    }
                }
            };
        }

        macro_rules! merge_set_field {
            ($field:ident) => {
                if self.baseline.$field != next_base.$field {
                    let old_base_set: BTreeSet<String> =
                        self.baseline.$field.iter().cloned().collect();
                    let old_draft_set: BTreeSet<String> =
                        self.draft.$field.iter().cloned().collect();
                    let user_added: BTreeSet<String> =
                        old_draft_set.difference(&old_base_set).cloned().collect();
                    let user_removed: BTreeSet<String> =
                        old_base_set.difference(&old_draft_set).cloned().collect();
                    let mut merged = next_base.$field.clone();
                    replay_set_edits(&mut merged, &user_added, &user_removed);
                    self.baseline.$field = next_base.$field.clone();
                    if self.draft.$field != merged {
                        self.draft.$field = merged;
                        changed = true;
                    }
                }
            };
        }

        merge_eq_field!(retain_uploaded);
        merge_eq_field!(auto_detect);
        merge_str_field!(preroll_secs, self.baseline.preroll_secs.to_string());
        if self.baseline.end_grace_secs.to_bits() != next_base.end_grace_secs.to_bits() {
            let user_dirty =
                self.draft.end_grace_secs.trim() != format_grace_secs(self.baseline.end_grace_secs);
            self.baseline.end_grace_secs = next_base.end_grace_secs;
            if !user_dirty {
                self.draft.end_grace_secs = next_draft.end_grace_secs.clone();
                changed = true;
            }
        }
        merge_str_field!(chunk_secs, self.baseline.chunk_secs.to_string());
        merge_eq_field!(use_default_blacklist);
        merge_set_field!(disabled_builtin_blacklist);
        merge_set_field!(custom_blacklist);
        merge_eq_field!(use_builtin_meeting_apps);
        merge_set_field!(disabled_builtin_meeting_apps);
        merge_set_field!(meeting_whitelist);
        merge_str_field!(
            whitelist_trigger_hold_secs,
            self.baseline.whitelist_trigger_hold_secs.to_string()
        );
        merge_eq_field!(capture_meeting_window_title);

        changed
    }

    fn record_bl_custom_added(&mut self, app: &str) {
        self.revs.custom_blacklist = self.revs.custom_blacklist.wrapping_add(1);
        self.record_set_journal(|j| j.record_bl_added(app));
    }

    fn record_bl_custom_removed(&mut self, app: &str) {
        self.revs.custom_blacklist = self.revs.custom_blacklist.wrapping_add(1);
        self.record_set_journal(|j| j.record_bl_removed(app));
    }

    fn record_bl_disabled_added(&mut self, app: &str) {
        self.revs.disabled_builtin_blacklist = self.revs.disabled_builtin_blacklist.wrapping_add(1);
        self.record_set_journal(|j| j.record_bl_dis_added(app));
    }

    fn record_bl_disabled_removed(&mut self, app: &str) {
        self.revs.disabled_builtin_blacklist = self.revs.disabled_builtin_blacklist.wrapping_add(1);
        self.record_set_journal(|j| j.record_bl_dis_removed(app));
    }

    fn record_wl_custom_added(&mut self, app: &str) {
        self.revs.meeting_whitelist = self.revs.meeting_whitelist.wrapping_add(1);
        self.record_set_journal(|j| j.record_wl_added(app));
    }

    fn record_wl_custom_removed(&mut self, app: &str) {
        self.revs.meeting_whitelist = self.revs.meeting_whitelist.wrapping_add(1);
        self.record_set_journal(|j| j.record_wl_removed(app));
    }

    fn record_wl_disabled_added(&mut self, key: &str) {
        self.revs.disabled_builtin_meeting_apps =
            self.revs.disabled_builtin_meeting_apps.wrapping_add(1);
        self.record_set_journal(|j| j.record_wl_dis_added(key));
    }

    fn record_wl_disabled_removed(&mut self, key: &str) {
        self.revs.disabled_builtin_meeting_apps =
            self.revs.disabled_builtin_meeting_apps.wrapping_add(1);
        self.record_set_journal(|j| j.record_wl_dis_removed(key));
    }

    pub fn add_blacklist_entry(&mut self, locale: Locale) -> Result<Option<String>, String> {
        let added = self.draft.add_blacklist_entry(locale)?;
        if let Some(ref app) = added {
            self.record_bl_custom_added(app);
        }
        Ok(added)
    }

    pub fn remove_blacklist_entry(&mut self, app: &str) -> bool {
        let norm = normalize_process_identifier(app);
        let removed = self.draft.remove_blacklist_entry(&norm);
        if removed {
            self.record_bl_custom_removed(&norm);
        }
        removed
    }

    pub fn toggle_builtin_blacklist_app(&mut self, identifier: &str) -> bool {
        let norm = normalize_process_identifier(identifier);
        if norm.is_empty() {
            return false;
        }
        let mut set: BTreeSet<String> = self
            .draft
            .disabled_builtin_blacklist
            .iter()
            .cloned()
            .collect();
        if set.remove(&norm) {
            self.draft.disabled_builtin_blacklist = set.into_iter().collect();
            self.record_bl_disabled_removed(&norm);
            true
        } else {
            set.insert(norm.clone());
            self.draft.disabled_builtin_blacklist = set.into_iter().collect();
            self.record_bl_disabled_added(&norm);
            false
        }
    }

    pub fn add_whitelist_entry(&mut self, locale: Locale) -> Result<Option<String>, String> {
        let added = self.draft.add_whitelist_entry(locale)?;
        if let Some(ref app) = added {
            self.record_wl_custom_added(app);
        }
        Ok(added)
    }

    pub fn remove_whitelist_entry(&mut self, app: &str) -> bool {
        let norm = normalize_process_identifier(app);
        let removed = self.draft.remove_whitelist_entry(&norm);
        if removed {
            self.record_wl_custom_removed(&norm);
        }
        removed
    }

    pub fn toggle_builtin_meeting_app(&mut self, key: &str) -> bool {
        let norm = normalize_process_identifier(key);
        if norm.is_empty() {
            return false;
        }
        let mut set: BTreeSet<String> = self
            .draft
            .disabled_builtin_meeting_apps
            .iter()
            .cloned()
            .collect();
        if set.remove(&norm) {
            self.draft.disabled_builtin_meeting_apps = set.into_iter().collect();
            self.record_wl_disabled_removed(&norm);
            true
        } else {
            set.insert(norm.clone());
            self.draft.disabled_builtin_meeting_apps = set.into_iter().collect();
            self.record_wl_disabled_added(&norm);
            false
        }
    }

    /// One-click picker action: adds `raw_id` to meeting detection (and clears exact conflicting
    /// exclusion rules so the app can actually trigger auto-recording).
    pub fn pick_add_to_meeting_whitelist(
        &mut self,
        raw_id: &str,
        locale: Locale,
    ) -> Result<String, String> {
        self.pick_add_to_meeting_whitelist_with_candidates(raw_id, &[], locale)
    }

    /// Atomic one-click picker action that evaluates all candidate identifiers (e.g. Windows MSIX
    /// package family name + `.exe`) against a tentative draft before mutating state so returning
    /// `Err` on a parent/prefix exclusion conflict leaves the draft and `is_dirty()` untouched.
    pub fn pick_add_to_meeting_whitelist_with_candidates(
        &mut self,
        raw_id: &str,
        match_identifiers: &[String],
        locale: Locale,
    ) -> Result<String, String> {
        let norm = normalize_process_identifier(raw_id);
        if norm.is_empty() {
            return Err(locale.t().feedback_invalid_empty_app_id.to_owned());
        }
        if norm.len() > MAX_BLACKLIST_ENTRY_BYTES {
            return Err(locale.fmt_entry_exceeds_max_bytes(true, MAX_BLACKLIST_ENTRY_BYTES));
        }

        let candidates = normalized_candidates(&norm, match_identifiers);

        // Evaluate tentative state first (no mutation to `self` until conflict checks pass).
        let mut tentative = self.draft.clone();
        tentative.remove_blacklist_entry(&norm);
        let should_disable_exact_builtin = DEFAULT_ENTERTAINMENT_BLACKLIST.contains(&norm.as_str())
            && tentative.is_builtin_blacklist_enabled(&norm);
        if should_disable_exact_builtin {
            let mut set: BTreeSet<String> = tentative
                .disabled_builtin_blacklist
                .iter()
                .cloned()
                .collect();
            set.insert(norm.clone());
            tentative.disabled_builtin_blacklist = set.into_iter().collect();
        }

        let tentative_bl = tentative.to_blacklist_config();
        let mut blocking: Option<(BlacklistMatchKind, String)> = None;
        for cand in &candidates {
            if let Some((kind, rule)) = tentative_bl.matching_rule_for_identifier(cand) {
                match kind {
                    BlacklistMatchKind::Custom => {
                        blocking = Some((kind, rule));
                        break;
                    }
                    BlacklistMatchKind::BuiltIn => {
                        if blocking.is_none() {
                            blocking = Some((kind, rule));
                        }
                    }
                }
            }
        }
        if let Some((kind, blocking_rule)) = blocking {
            let is_custom = matches!(kind, BlacklistMatchKind::Custom);
            return Err(locale.fmt_picker_blocked_by_exclusion(&norm, is_custom, &blocking_rule));
        }

        // Conflict checks passed — now apply the exact exclusion overrides atomically.
        let _ = self.remove_blacklist_entry(&norm);
        if should_disable_exact_builtin {
            self.toggle_builtin_blacklist_app(&norm);
        }

        // If any candidate matches a built-in meeting family while built-ins are on, re-enable it.
        if self.draft.use_builtin_meeting_apps
            && let Some(builtin_id) = candidates
                .iter()
                .find_map(|cand| classify_meeting_app(cand))
        {
            let key = builtin_id.as_str();
            if self.draft.disabled_builtin_meeting_apps.iter().any(|k| k == key) {
                self.toggle_builtin_meeting_app(key);
                return Ok(locale.fmt_picker_reenabled_builtin_meeting(key));
            }
            return Ok(locale.fmt_picker_already_covered_builtin_meeting(&norm, key));
        }

        let detector_cfg = self.draft.to_detector_config(tentative_bl);
        if let Some(covering) = candidates
            .iter()
            .find_map(|cand| detector_cfg.match_custom_whitelist_identifier(cand))
        {
            return Ok(locale.fmt_picker_already_covered_custom_whitelist(&norm, &covering));
        }

        match self.draft.add_whitelist_identifier(&norm, locale)? {
            Some(added) => {
                self.record_wl_custom_added(&added);
                Ok(locale.fmt_added_to_whitelist(&added))
            }
            None => Ok(locale.fmt_picker_already_in_custom_whitelist(&norm)),
        }
    }

    /// One-click picker action: adds `raw_id` to the exclusion blacklist (and removes it from
    /// custom meeting whitelist so rules do not conflict).
    pub fn pick_add_to_exclusion_blacklist(
        &mut self,
        raw_id: &str,
        locale: Locale,
    ) -> Result<String, String> {
        let norm = normalize_process_identifier(raw_id);
        if norm.is_empty() {
            return Err(locale.t().feedback_invalid_empty_app_id.to_owned());
        }
        if norm.len() > MAX_BLACKLIST_ENTRY_BYTES {
            return Err(locale.fmt_entry_exceeds_max_bytes(false, MAX_BLACKLIST_ENTRY_BYTES));
        }

        let _ = self.remove_whitelist_entry(&norm);

        if DEFAULT_ENTERTAINMENT_BLACKLIST.contains(&norm.as_str())
            && self.draft.use_default_blacklist
        {
            if !self.draft.is_builtin_blacklist_enabled(&norm) {
                self.toggle_builtin_blacklist_app(&norm);
                return Ok(locale.fmt_picker_reenabled_builtin_exclusion(&norm));
            }
            return Ok(locale.fmt_picker_already_in_builtin_exclusion(&norm));
        }

        match self.draft.add_blacklist_identifier(&norm, locale)? {
            Some(added) => {
                self.record_bl_custom_added(&added);
                Ok(locale.fmt_added_to_blacklist(&added))
            }
            None => Ok(locale.fmt_picker_already_in_custom_blacklist(&norm)),
        }
    }

    fn start_save_now(&mut self, locale: Locale) -> Result<(u64, SettingsSaveDelta), String> {
        let delta = self.draft.build_save_delta(&self.baseline, locale)?;
        let expected_post_fp = expected_post_commit_credential_fingerprint(
            self.baseline.disk_server_url.as_deref(),
            self.baseline.disk_auth_token_configured,
            &self.baseline.disk_credential_fingerprint,
            &delta,
        );
        self.next_save_seq = self.next_save_seq.wrapping_add(1);
        let seq = self.next_save_seq;
        self.save_pipeline = SavePipeline::InFlight {
            active: Box::new(PendingSave::new(seq, self.revs.clone(), expected_post_fp)),
            queued: None,
        };
        Ok((seq, delta))
    }

    pub fn request_save(&mut self, locale: Locale) -> Result<SaveRequest, String> {
        match &mut self.save_pipeline {
            SavePipeline::Idle => {
                if !self.draft.is_dirty(&self.baseline) {
                    return Ok(SaveRequest::NothingToSave);
                }
                let (seq, delta) = self.start_save_now(locale)?;
                Ok(SaveRequest::Dispatch {
                    seq,
                    delta: Box::new(delta),
                })
            }
            SavePipeline::InFlight { active, queued } => {
                if let Some(existing) = queued.as_ref() {
                    if self.revs == existing.submitted_revs {
                        return Ok(SaveRequest::AlreadyInFlight);
                    }
                } else if !active.has_post_submit_edits(&self.revs) {
                    return Ok(SaveRequest::AlreadyInFlight);
                }
                let errors = self.draft.field_errors(locale);
                match errors.count() {
                    0 => {}
                    1 => return Err(errors.first_labeled(locale).unwrap_or_default()),
                    n => return Err(locale.fmt_field_errors_summary(n)),
                }
                *queued = Some(Box::new(QueuedSave {
                    locale,
                    submitted_revs: self.revs.clone(),
                    frozen_draft: self.draft.clone(),
                    queued_sets: active.post_submit_sets.clone(),
                    post_queue_sets: SetEditJournal::default(),
                }));
                Ok(SaveRequest::Queued)
            }
        }
    }

    pub fn discard_failed_save(&mut self, seq: u64) -> bool {
        match &self.save_pipeline {
            SavePipeline::InFlight { active, .. } if active.seq == seq => {
                self.save_pipeline = SavePipeline::Idle;
                true
            }
            _ => false,
        }
    }

    /// Reconciles a committed save receipt against fresh disk state and, when a follow-up save
    /// was queued during the in-flight request, computes the next delta from the frozen queued
    /// intent against the new committed baseline while preserving post-queue edits uncommitted.
    pub fn apply_save_done(
        &mut self,
        seq: u64,
        disk_res: anyhow::Result<RecorderConfig>,
    ) -> SaveDoneOutcome {
        if seq <= self.applied_save_seq {
            return SaveDoneOutcome::Ignored;
        }
        let SavePipeline::InFlight { active, .. } = &self.save_pipeline else {
            return SaveDoneOutcome::Ignored;
        };
        if active.seq != seq {
            return SaveDoneOutcome::Ignored;
        }
        let SavePipeline::InFlight {
            active: pending,
            queued,
        } = std::mem::replace(&mut self.save_pipeline, SavePipeline::Idle)
        else {
            return SaveDoneOutcome::Ignored;
        };
        self.applied_save_seq = seq;

        let disk_cfg = match disk_res {
            Ok(cfg) => cfg,
            Err(err) => {
                let load_err = format!("{err:#}");
                self.baseline.load_error = Some(load_err.clone());
                let had_queued_save = queued.is_some();
                if let Some(q) = queued
                    && self.revs.auth_token == q.submitted_revs.auth_token
                    && q.submitted_revs.auth_token != pending.submitted_revs.auth_token
                    && q.frozen_draft.clear_auth_token
                {
                    self.draft.clear_auth_token = true;
                }
                return SaveDoneOutcome::ReceiptReloadFailed {
                    error: load_err,
                    had_queued_save,
                };
            }
        };

        let (new_baseline, disk_draft) = SettingsBaseline::from_load_result(Ok(disk_cfg));

        let Some(q) = queued else {
            let mut merged_draft = disk_draft;
            replay_scalar_edits(
                &mut merged_draft,
                &self.draft,
                &pending.submitted_revs,
                &self.revs,
                true,
            );
            pending.post_submit_sets.replay_onto(&mut merged_draft);
            merged_draft.blacklist_input = self.draft.blacklist_input.clone();
            merged_draft.whitelist_input = self.draft.whitelist_input.clone();

            self.baseline = new_baseline;
            self.draft = merged_draft;
            return SaveDoneOutcome::Idle;
        };

        let mut queued_target = disk_draft.clone();
        replay_scalar_edits(
            &mut queued_target,
            &q.frozen_draft,
            &pending.submitted_revs,
            &q.submitted_revs,
            true,
        );
        q.queued_sets.replay_onto(&mut queued_target);

        let mut ui_draft = disk_draft;
        replay_scalar_edits(
            &mut ui_draft,
            &q.frozen_draft,
            &pending.submitted_revs,
            &q.submitted_revs,
            false,
        );
        if q.submitted_revs.auth_token != pending.submitted_revs.auth_token
            && self.revs.auth_token == q.submitted_revs.auth_token
        {
            ui_draft.auth_token_input = self.draft.auth_token_input.clone();
            ui_draft.clear_auth_token = self.draft.clear_auth_token;
        }
        replay_scalar_edits(
            &mut ui_draft,
            &self.draft,
            &q.submitted_revs,
            &self.revs,
            true,
        );
        q.queued_sets.replay_onto(&mut ui_draft);
        q.post_queue_sets.replay_onto(&mut ui_draft);
        ui_draft.blacklist_input = self.draft.blacklist_input.clone();
        ui_draft.whitelist_input = self.draft.whitelist_input.clone();

        self.baseline = new_baseline;
        self.draft = ui_draft;

        if !queued_target.is_dirty(&self.baseline) {
            return SaveDoneOutcome::Idle;
        }

        match queued_target.build_save_delta(&self.baseline, q.locale) {
            Ok(mut delta) => {
                delta.expected_credential_fingerprint =
                    Some(pending.expected_post_commit_credential_fp.clone());
                let next_expected_fp = if delta.touches_credentials() {
                    expected_post_commit_credential_fingerprint(
                        self.baseline.disk_server_url.as_deref(),
                        self.baseline.disk_auth_token_configured,
                        &pending.expected_post_commit_credential_fp,
                        &delta,
                    )
                } else {
                    self.baseline.disk_credential_fingerprint.clone()
                };
                self.next_save_seq = self.next_save_seq.wrapping_add(1);
                let next_seq = self.next_save_seq;
                self.save_pipeline = SavePipeline::InFlight {
                    active: Box::new(PendingSave {
                        seq: next_seq,
                        submitted_revs: q.submitted_revs,
                        post_submit_sets: q.post_queue_sets,
                        expected_post_commit_credential_fp: next_expected_fp,
                    }),
                    queued: None,
                };
                SaveDoneOutcome::DispatchNext {
                    seq: next_seq,
                    delta: Box::new(delta),
                    locale: q.locale,
                }
            }
            Err(error) => SaveDoneOutcome::QueuedValidationFailed {
                error,
                has_field_errors: queued_target.field_errors(q.locale).count() > 0
                    || self.draft.field_errors(q.locale).count() > 0,
            },
        }
    }
}

fn replay_set_edits(
    target: &mut Vec<String>,
    added: &BTreeSet<String>,
    removed: &BTreeSet<String>,
) {
    if added.is_empty() && removed.is_empty() {
        return;
    }
    let mut set: BTreeSet<String> = target.iter().cloned().collect();
    for item in removed {
        set.remove(item);
    }
    for item in added {
        set.insert(item.clone());
    }
    *target = set.into_iter().collect();
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AppRuleMembership {
    MeetingBuiltIn,
    MeetingCustom,
    ExcludedBuiltIn,
    ExcludedCustom,
    None,
}

impl AppRuleMembership {
    pub fn badge_label(self, locale: Locale) -> &'static str {
        let t = locale.t();
        match self {
            Self::MeetingBuiltIn => t.badge_builtin_meeting,
            Self::MeetingCustom => t.badge_custom_meeting,
            Self::ExcludedBuiltIn => t.badge_builtin_excluded,
            Self::ExcludedCustom => t.badge_custom_excluded,
            Self::None => t.badge_normal,
        }
    }

    pub fn is_meeting(self) -> bool {
        matches!(self, Self::MeetingBuiltIn | Self::MeetingCustom)
    }

    pub fn is_excluded(self) -> bool {
        matches!(self, Self::ExcludedBuiltIn | Self::ExcludedCustom)
    }
}

fn normalized_candidates(primary: &str, extras: &[String]) -> Vec<String> {
    let mut out = Vec::with_capacity(1 + extras.len());
    for raw in std::iter::once(primary).chain(extras.iter().map(String::as_str)) {
        let norm = normalize_process_identifier(raw);
        if !norm.is_empty() && !out.iter().any(|existing| existing == &norm) {
            out.push(norm);
        }
    }
    out
}

pub fn app_rule_membership_for_candidates(
    candidates: &[String],
    draft: &SettingsDraft,
) -> AppRuleMembership {
    if candidates.is_empty() {
        return AppRuleMembership::None;
    }
    let blacklist = draft.to_blacklist_config();
    let mut builtin_excluded = false;
    for cand in candidates {
        match blacklist.classify_identifier(cand) {
            Some(BlacklistMatchKind::Custom) => return AppRuleMembership::ExcludedCustom,
            Some(BlacklistMatchKind::BuiltIn) => builtin_excluded = true,
            None => {}
        }
    }
    if builtin_excluded {
        return AppRuleMembership::ExcludedBuiltIn;
    }
    for cand in candidates {
        if let Some(app_id) = classify_meeting_app(cand)
            && draft.is_builtin_meeting_enabled(app_id.as_str())
        {
            return AppRuleMembership::MeetingBuiltIn;
        }
    }
    let detector_cfg = draft.to_detector_config(blacklist);
    for cand in candidates {
        if detector_cfg.match_custom_whitelist_identifier(cand).is_some() {
            return AppRuleMembership::MeetingCustom;
        }
    }
    AppRuleMembership::None
}

pub fn app_rule_membership(identifier: &str, draft: &SettingsDraft) -> AppRuleMembership {
    let candidates = normalized_candidates(identifier, &[]);
    app_rule_membership_for_candidates(&candidates, draft)
}

/// The built-in meeting app family key an identifier belongs to, if any.
pub fn meeting_app_key_for_identifier(identifier: &str) -> Option<&'static str> {
    let id = classify_meeting_app(identifier)?;
    BUILTIN_MEETING_APPS
        .iter()
        .find(|spec| spec.app_id == id)
        .map(|spec| spec.key)
}

/// Names of meeting apps that an exclusion rule silently disables: exclusion wins over meeting
/// detection, so these apps neither start a recording nor get their sound captured.
pub fn blocked_meeting_app_names(draft: &SettingsDraft, locale: Locale) -> Vec<String> {
    let blacklist = draft.to_blacklist_config();
    let mut out = Vec::new();
    if draft.use_builtin_meeting_apps {
        for spec in BUILTIN_MEETING_APPS {
            if draft.is_builtin_meeting_enabled(spec.key) {
                let matched: Vec<&str> = spec
                    .identifiers
                    .iter()
                    .copied()
                    .filter(|id| blacklist.classify_identifier(id).is_some())
                    .collect();
                if !matched.is_empty() {
                    let display = locale.builtin_meeting_display_name(spec.key);
                    if spec.category == heard_recorder::detect::rules::MeetingAppCategory::Browser
                        && matched.len() < spec.identifiers.len()
                    {
                        out.push(format!("{display} ({})", matched.join(", ")));
                    } else {
                        out.push(display.to_owned());
                    }
                }
            }
        }
    }
    for entry in &draft.meeting_whitelist {
        if blacklist.classify_identifier(entry).is_some() {
            out.push(entry.clone());
        }
    }
    out
}

/// Feedback for an exclusion that was just added: a warning when it hits a meeting app.
pub fn exclusion_added_feedback(identifier: &str, base_msg: String, locale: Locale) -> (bool, String) {
    match meeting_app_key_for_identifier(identifier) {
        Some(key) => (
            true,
            locale.fmt_excluded_meeting_app_warning(
                identifier,
                locale.builtin_meeting_display_name(key),
            ),
        ),
        None => (false, base_msg),
    }
}

/// Background system daemons (e.g. `corespeechd`) that use audio but are not apps a user would
/// pick as a meeting app or exclude; hiding them keeps the picker list meaningful.
pub fn is_background_system_process(app: &ActiveAudioAppSnapshot) -> bool {
    let id = app.identifier.to_ascii_lowercase();
    if id == "app.heard.desktop" {
        return true;
    }
    if app.classification != heard_recorder::runtime::AudioAppClassification::Normal {
        return false;
    }
    let lowercase_single_token = !app.app_name.is_empty()
        && !app.app_name.contains(' ')
        && app.app_name.chars().all(|c| !c.is_ascii_uppercase());
    if !lowercase_single_token {
        return false;
    }
    id.starts_with("com.apple.")
        || (!id.contains('.') && app.app_name.ends_with('d') && app.app_name.len() >= 4)
}

pub fn active_audio_app_rule_membership(
    app: &ActiveAudioAppSnapshot,
    draft: &SettingsDraft,
) -> AppRuleMembership {
    let candidates = normalized_candidates(&app.identifier, &app.match_identifiers);
    app_rule_membership_for_candidates(&candidates, draft)
}

pub fn format_active_audio_row_title(app: &ActiveAudioAppSnapshot, locale: Locale) -> String {
    let display = truncate_display_text(&app.app_name, 28);
    let io_tag = locale.active_audio_io_tag(app.is_output_active, app.is_input_active);
    format!("{display}  [{io_tag}]")
}

pub fn filter_active_audio_apps(
    apps: &[ActiveAudioAppSnapshot],
    query: &str,
) -> Vec<ActiveAudioAppSnapshot> {
    let q = query.trim().to_ascii_lowercase();
    apps.iter()
        .filter(|app| !is_background_system_process(app))
        .filter(|app| {
            q.is_empty()
                || app.app_name.to_ascii_lowercase().contains(&q)
                || app.identifier.to_ascii_lowercase().contains(&q)
        })
        .cloned()
        .collect()
}

fn installed_app_matches_query(app: &InstalledApp, q: &str) -> bool {
    q.is_empty()
        || app.display_name.to_ascii_lowercase().contains(q)
        || app.identifier.to_ascii_lowercase().contains(q)
}

pub fn count_matching_installed_apps(apps: &[InstalledApp], query: &str) -> usize {
    let q = query.trim().to_ascii_lowercase();
    apps.iter()
        .filter(|app| installed_app_matches_query(app, &q))
        .count()
}

pub fn filter_installed_apps(
    apps: &[InstalledApp],
    query: &str,
    limit: usize,
) -> Vec<InstalledApp> {
    let q = query.trim().to_ascii_lowercase();
    apps.iter()
        .filter(|app| installed_app_matches_query(app, &q))
        .take(limit)
        .cloned()
        .collect()
}

pub fn filter_builtin_meeting_apps(
    query: &str,
    locale: Locale,
) -> Vec<&'static BuiltinMeetingAppSpec> {
    let q = query.trim().to_ascii_lowercase();
    BUILTIN_MEETING_APPS
        .iter()
        .filter(|spec| {
            q.is_empty()
                || spec.key.contains(&q)
                || spec.display_name.to_ascii_lowercase().contains(&q)
                || locale
                    .builtin_meeting_display_name(spec.key)
                    .to_ascii_lowercase()
                    .contains(&q)
                || spec.identifiers.iter().any(|id| id.contains(&q))
        })
        .collect()
}

pub fn filter_builtin_blacklist_entries(query: &str) -> Vec<&'static BuiltinBlacklistEntry> {
    let q = query.trim().to_ascii_lowercase();
    BUILTIN_BLACKLIST_ENTRIES
        .iter()
        .filter(|entry| {
            q.is_empty()
                || entry.identifier.contains(&q)
                || entry.display_name.to_ascii_lowercase().contains(&q)
                || entry.platform.contains(&q)
        })
        .collect()
}

pub fn truncate_display_text(raw: &str, max_chars: usize) -> String {
    let trimmed = raw.trim();
    if max_chars == 0 {
        return String::new();
    }
    if trimmed.chars().count() <= max_chars {
        trimmed.to_owned()
    } else if max_chars == 1 {
        "…".to_owned()
    } else {
        let mut out: String = trimmed.chars().take(max_chars - 1).collect();
        out.push('…');
        out
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct QuickStartDraft {
    pub title_hint: String,
    pub tags_input: String,
}

impl QuickStartDraft {
    fn parsed_tags(&self) -> Vec<String> {
        let mut seen = BTreeSet::new();
        let mut tags = Vec::new();
        for raw in self.tags_input.split([',', ';', '，']) {
            let trimmed = raw.trim();
            if !trimmed.is_empty() && seen.insert(trimmed.to_owned()) {
                tags.push(trimmed.to_owned());
            }
        }
        tags
    }

    pub fn into_start_args(&self) -> (Option<String>, Vec<String>) {
        let title_hint = {
            let t = self.title_hint.trim();
            if t.is_empty() {
                None
            } else {
                Some(t.to_owned())
            }
        };
        (title_hint, self.parsed_tags())
    }

    /// Converts the draft into arguments for Quick Note metadata updates, preserving `Some("")`
    /// when the title field is blank so an unwanted/auto-captured local `title_hint` can be
    /// explicitly cleared instead of silently keeping the previous value.
    pub fn into_quick_note_args(&self) -> (Option<String>, Vec<String>) {
        (Some(self.title_hint.trim().to_owned()), self.parsed_tags())
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ConnectionTestTone {
    Neutral,
    Success,
    Error,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ConnectionTestDisplay {
    pub tone: ConnectionTestTone,
    pub message: String,
}

impl ConnectionTestDisplay {
    pub fn from_report(report: &ServerConnectionReport, locale: Locale) -> Self {
        match &report.status {
            ConnectionCheckStatus::Connected { latency_ms } => Self {
                tone: ConnectionTestTone::Success,
                message: match report.capabilities.as_ref() {
                    Some(caps) => {
                        locale.fmt_conn_connected_with_capabilities(*latency_ms, caps)
                    }
                    None => locale.fmt_conn_connected(*latency_ms),
                },
            },
            ConnectionCheckStatus::AuthFailed { status } => Self {
                tone: ConnectionTestTone::Error,
                message: locale.fmt_conn_auth_failed(*status),
            },
            ConnectionCheckStatus::NotHeardServer { status, detail } => Self {
                tone: ConnectionTestTone::Error,
                message: if (500..600).contains(status) {
                    locale.fmt_conn_server_error(*status, detail)
                } else {
                    locale.fmt_conn_not_heard_server(*status, detail)
                },
            },
            ConnectionCheckStatus::Unreachable { detail } => Self {
                tone: ConnectionTestTone::Error,
                message: locale.fmt_conn_unreachable(detail),
            },
            ConnectionCheckStatus::InvalidConfig { detail } => Self {
                tone: ConnectionTestTone::Error,
                message: locale.fmt_conn_invalid_url(detail),
            },
        }
    }
}

/// Non-secret structural snapshot of the effective Server URL and credential state being probed.
/// Used to detect Save, Reload, or Runtime snapshot changes that invalidate an in-flight or
/// displayed connection test result without retaining any raw secret.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProbeContext {
    pub effective_server_url: Option<String>,
    pub runtime_server_url: Option<String>,
    pub server_configured: bool,
    pub server_url_override_active: bool,
    pub auth_token_override_active: bool,
    pub loopback_token_discovered: bool,
    pub auth_token_revision: u64,
    pub disk_credential_fingerprint: String,
    pub clear_auth_token: bool,
    pub has_draft_token_input: bool,
}

impl ProbeContext {
    pub fn from_state(form: &SettingsFormState, status: &RuntimeStatusSnapshot) -> Self {
        Self {
            effective_server_url: effective_server_url_for_ui(&form.draft, status),
            runtime_server_url: status.server_url.clone(),
            server_configured: status.server_configured,
            server_url_override_active: status.server_url_override_active,
            auth_token_override_active: status.auth_token_override_active,
            loopback_token_discovered: status.loopback_token_discovered,
            auth_token_revision: status.auth_token_revision,
            disk_credential_fingerprint: form.baseline.disk_credential_fingerprint.clone(),
            clear_auth_token: form.draft.clear_auth_token,
            has_draft_token_input: !form.draft.auth_token_input.trim().is_empty(),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum ConnectionTestOutcome {
    Testing,
    Finished(Box<ServerConnectionReport>),
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ConnectionTestState {
    next_seq: u64,
    active_probe_seq: Option<u64>,
    active_probe_stale: bool,
    active_probe_ctx: Option<ProbeContext>,
    displayed_ctx: Option<ProbeContext>,
    outcome: Option<ConnectionTestOutcome>,
}

impl ConnectionTestState {
    pub fn is_testing(&self) -> bool {
        self.active_probe_seq.is_some()
    }

    pub fn has_display(&self) -> bool {
        self.outcome.is_some()
    }

    pub fn display_for(&self, locale: Locale) -> Option<ConnectionTestDisplay> {
        match self.outcome.as_ref()? {
            ConnectionTestOutcome::Testing => Some(ConnectionTestDisplay {
                tone: ConnectionTestTone::Neutral,
                message: locale.t().testing_connection.to_owned(),
            }),
            ConnectionTestOutcome::Finished(report) => {
                Some(ConnectionTestDisplay::from_report(report, locale))
            }
        }
    }

    pub fn begin(&mut self, ctx: ProbeContext) -> Option<u64> {
        if self.active_probe_seq.is_some() {
            return None;
        }
        self.next_seq = self.next_seq.wrapping_add(1);
        let seq = self.next_seq;
        self.active_probe_seq = Some(seq);
        self.active_probe_stale = false;
        self.active_probe_ctx = Some(ctx.clone());
        self.displayed_ctx = Some(ctx);
        self.outcome = Some(ConnectionTestOutcome::Testing);
        Some(seq)
    }

    pub fn finish(
        &mut self,
        seq: u64,
        current_ctx: &ProbeContext,
        report: &ServerConnectionReport,
        locale: Locale,
    ) -> Option<ConnectionTestDisplay> {
        if self.active_probe_seq != Some(seq) {
            return None;
        }
        self.active_probe_seq = None;
        let probe_ctx = self.active_probe_ctx.take();
        let was_stale = std::mem::replace(&mut self.active_probe_stale, false);
        if was_stale || probe_ctx.as_ref() != Some(current_ctx) {
            return None;
        }
        let display = ConnectionTestDisplay::from_report(report, locale);
        self.displayed_ctx = Some(current_ctx.clone());
        self.outcome = Some(ConnectionTestOutcome::Finished(Box::new(report.clone())));
        Some(display)
    }

    /// Invalidates any displayed or in-flight result (e.g. after editing Server URL or Auth Token,
    /// saving credential changes, or reloading settings) while keeping `is_testing()` true until
    /// the in-flight background probe finishes so overlapping probes are never spawned.
    /// Returns `true` if a visible or non-stale probe was cleared.
    pub fn invalidate(&mut self) -> bool {
        let had_display = self.outcome.take().is_some();
        self.displayed_ctx = None;
        let had_valid_active = self.active_probe_seq.is_some() && !self.active_probe_stale;
        if self.active_probe_seq.is_some() {
            self.active_probe_stale = true;
        }
        had_display || had_valid_active
    }

    /// Invalidates any displayed or in-flight result if the effective Server URL or credential
    /// context changed (e.g. via Save, Reload, or a Runtime snapshot update). Unrelated runtime
    /// ticks leave an active or displayed probe untouched.
    pub fn reconcile_context(&mut self, current_ctx: &ProbeContext) -> bool {
        let active_mismatch = self.active_probe_seq.is_some()
            && !self.active_probe_stale
            && self.active_probe_ctx.as_ref() != Some(current_ctx);
        let display_mismatch =
            self.outcome.is_some() && self.displayed_ctx.as_ref() != Some(current_ctx);
        if active_mismatch || display_mismatch {
            self.invalidate()
        } else {
            false
        }
    }
}

/// Returns `true` when the user has unsaved edits to the Server URL or Auth Token fields in the
/// Settings draft compared against the persisted baseline.
pub fn draft_has_unsaved_credential_edits(form: &SettingsFormState) -> bool {
    let draft_url = form.draft.server_url.trim();
    let baseline_url = form
        .baseline
        .disk_server_url
        .as_deref()
        .map(str::trim)
        .unwrap_or("");
    draft_url != baseline_url
        || !form.draft.auth_token_input.trim().is_empty()
        || form.draft.clear_auth_token
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LocalInferPillTone {
    Ok,
    Warn,
    Error,
    Sleep,
    Neutral,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LocalInferVisualMode {
    OnlineSaturated,
    OnlineInferring,
    OnlineLoaded,
    OnlineSleeping,
    Paused,
    Offline,
    CloudOnly,
    ServerUnconfigured,
    UnsavedCredentials,
    CheckingInitial,
    LegacyServer,
    ServerAuthError,
    ServerUnreachable,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum LocalInferControlAction {
    Pause,
    Resume,
    Unload,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LocalInferStageState {
    Loaded,
    Sleeping,
    Offline,
    Disabled,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LocalInferSlotCell {
    Empty,
    Active,
    Queued,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LocalInferStageBadge {
    pub head_title: &'static str,
    pub head_badge: String,
    pub model_label: String,
    pub sub_label: Option<String>,
    pub state: LocalInferStageState,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LocalInferRuntimeView {
    pub checked_short: Option<String>,
    pub url: String,
    pub backend_to_device: String,
    pub load_policy: String,
    pub idle_unload: String,
    pub threads: String,
    pub concurrency: String,
    pub max_upload: String,
    pub upload_timeout: String,
    pub auto_download: String,
    pub last_checked: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LocalInferModelsView {
    pub asr: String,
    pub diarizer: String,
    pub aligner: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LocalInferDrawerView {
    pub runtime: LocalInferRuntimeView,
    pub models: LocalInferModelsView,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LocalInferCardPresentation {
    pub mode: LocalInferVisualMode,
    pub pill_tone: LocalInferPillTone,
    pub pill_has_dot: bool,
    pub status_pill_text: String,
    pub device_badge: Option<String>,
    pub source_badge: Option<&'static str>,
    pub cloud_asr_badge: Option<String>,
    pub slot_cells: Vec<LocalInferSlotCell>,
    pub slot_summary: Option<String>,
    pub slot_saturated: bool,
    pub checked_short: Option<String>,
    pub show_pause_resume: bool,
    pub is_paused: bool,
    pub pause_resume_label: &'static str,
    pub pause_resume_enabled: bool,
    pub show_unload: bool,
    pub unload_label: &'static str,
    pub unload_enabled: bool,
    pub refresh_button_label: &'static str,
    pub refresh_enabled: bool,
    pub can_expand: bool,
    pub expanded: bool,
    pub toggle_expand_label: &'static str,
    pub stages: Vec<LocalInferStageBadge>,
    pub offline_error_title: Option<String>,
    pub offline_error_detail: Option<String>,
    pub offline_reassurance: Option<&'static str>,
    pub info_title: Option<String>,
    pub info_hint: Option<String>,
    pub is_error_card: bool,
    pub drawer: Option<LocalInferDrawerView>,
}

pub fn format_device_badge(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return None;
    }
    let normalized = match trimmed.to_ascii_lowercase().as_str() {
        "metal" | "mps" => "Metal".to_owned(),
        "cuda" => "CUDA".to_owned(),
        "vulkan" => "Vulkan".to_owned(),
        "cpu" => "CPU".to_owned(),
        "cpu_accel" | "cpu-accel" => "CPU Accel".to_owned(),
        "auto" => "Auto".to_owned(),
        _ => trimmed.to_owned(),
    };
    Some(normalized)
}

fn format_checked_timestamps(raw: Option<&str>) -> (Option<String>, String) {
    let Some(ts) = raw.map(str::trim).filter(|s| !s.is_empty()) else {
        return (None, "—".to_owned());
    };
    if let Some((date_part, rest)) = ts.split_once('T') {
        let time_core = rest
            .trim_end_matches('Z')
            .split(['+', '-'])
            .next()
            .unwrap_or(rest);
        let hhmmss = time_core.split('.').next().unwrap_or(time_core).trim();
        if !date_part.is_empty() && !hhmmss.is_empty() {
            let suffix = if ts.ends_with('Z') { " UTC" } else { "" };
            return (
                Some(format!("{hhmmss}{suffix}")),
                format!("{date_part} {hhmmss}{suffix}"),
            );
        }
    }
    (Some(ts.to_owned()), ts.to_owned())
}

fn strip_backend_filename(raw: &str) -> &str {
    let after_slash = raw.rsplit('/').next().unwrap_or(raw).trim();
    after_slash
        .strip_suffix(".gguf")
        .or_else(|| after_slash.strip_suffix(".GGUF"))
        .or_else(|| after_slash.strip_suffix(".onnx"))
        .or_else(|| after_slash.strip_suffix(".ONNX"))
        .unwrap_or(after_slash)
}

fn detect_backend_format(raw: &str) -> Option<&'static str> {
    let trimmed = raw.trim();
    let lower = trimmed.to_ascii_lowercase();
    if lower.starts_with("mlx/")
        || lower.starts_with("mlx-community/")
        || lower.contains("/mlx-")
        || lower.contains("mlx_")
    {
        Some("MLX")
    } else if lower.ends_with(".gguf") {
        Some("GGUF")
    } else if lower.ends_with(".onnx") {
        Some("ONNX")
    } else if lower.starts_with("crispasr/") {
        Some("CrispASR")
    } else {
        None
    }
}

const MODEL_QUANT_SPECS: &[(&str, &str)] = &[
    ("8BIT", "8-bit"),
    ("8-BIT", "8-bit"),
    ("6BIT", "6-bit"),
    ("6-BIT", "6-bit"),
    ("4BIT", "4-bit"),
    ("4-BIT", "4-bit"),
    ("Q5_K_M", "Q5_K_M"),
    ("Q5_K_S", "Q5_K_S"),
    ("Q4_K_M", "Q4_K_M"),
    ("Q4_K_S", "Q4_K_S"),
    ("Q8_0", "Q8_0"),
    ("Q6_K", "Q6_K"),
    ("Q5_K", "Q5_K"),
    ("Q4_K", "Q4_K"),
    ("Q4_0", "Q4_0"),
    ("BF16", "BF16"),
    ("FP16", "FP16"),
    ("F16", "F16"),
    ("FP32", "F32"),
    ("F32", "F32"),
];

fn extract_model_quant(stem: &str) -> (Option<&'static str>, &str) {
    let upper = stem.to_ascii_uppercase();
    for &(tok, display) in MODEL_QUANT_SPECS {
        for sep in ['-', '_'] {
            let suffix = format!("{sep}{tok}");
            if upper.ends_with(&suffix) && stem.len() > suffix.len() {
                return (Some(display), &stem[..stem.len() - suffix.len()]);
            }
        }
    }
    for &(tok, display) in MODEL_QUANT_SPECS {
        if upper == tok
            || upper.contains(&format!("-{tok}-"))
            || upper.contains(&format!("_{tok}_"))
            || upper.contains(&format!("-{tok}_"))
            || upper.contains(&format!("_{tok}-"))
        {
            return (Some(display), stem);
        }
    }
    (None, stem)
}

fn combine_quant_and_format(quant: Option<&str>, fmt_tag: Option<&str>) -> Option<String> {
    match (quant, fmt_tag) {
        (Some(q), Some(f)) => Some(format!("{q} · {f}")),
        (Some(q), None) => Some(q.to_owned()),
        (None, Some(f)) => Some(f.to_owned()),
        (None, None) => None,
    }
}

pub fn parse_asr_model_short(asr_backend: Option<&str>) -> (String, Option<String>) {
    let Some(raw) = asr_backend.map(str::trim).filter(|s| !s.is_empty()) else {
        return ("VibeVoice-ASR".to_owned(), None);
    };
    let fmt_tag = detect_backend_format(raw);
    let stem = strip_backend_filename(raw);
    let (quant, base_stem) = extract_model_quant(stem);
    let lower = raw.to_ascii_lowercase();
    let label = if lower.contains("vibevoice-asr")
        || lower.contains("vibevoice_asr")
        || lower.contains("/vibevoice/")
    {
        "VibeVoice-ASR".to_owned()
    } else if lower.contains("qwen3-asr") || lower.contains("qwen3_asr") {
        if lower.contains("1.7b") {
            "Qwen3-ASR 1.7B".to_owned()
        } else if lower.contains("0.6b") {
            "Qwen3-ASR 0.6B".to_owned()
        } else {
            "Qwen3-ASR".to_owned()
        }
    } else {
        base_stem.to_owned()
    };
    (label, combine_quant_and_format(quant, fmt_tag))
}

pub fn parse_diar_model_short(
    diar_backend: Option<&str>,
    locale: Locale,
) -> Option<(String, Option<String>)> {
    let raw = diar_backend.map(str::trim).filter(|s| !s.is_empty())?;
    let fmt_tag = detect_backend_format(raw);
    let stem = strip_backend_filename(raw);
    if stem.eq_ignore_ascii_case("native") {
        return Some((
            locale.fmt_li_native_diarizer().to_owned(),
            fmt_tag.map(str::to_owned),
        ));
    }
    let (quant, base_stem) = extract_model_quant(stem);
    let lower = raw.to_ascii_lowercase();
    let label = if lower.contains("nemotron-3") || lower.contains("nemotron_3") {
        "Nemotron 3".to_owned()
    } else if lower.contains("nemotron") {
        "Nemotron".to_owned()
    } else if lower.contains("sortformer") {
        "Sortformer".to_owned()
    } else if lower.contains("foxnose") {
        "FoxNose".to_owned()
    } else {
        base_stem.to_owned()
    };
    Some((label, combine_quant_and_format(quant, fmt_tag)))
}

pub fn parse_aligner_model_short(aligner_backend: Option<&str>) -> Option<(String, Option<String>)> {
    let raw = aligner_backend.map(str::trim).filter(|s| !s.is_empty())?;
    let fmt_tag = detect_backend_format(raw);
    let stem = strip_backend_filename(raw);
    let (quant, base_stem) = extract_model_quant(stem);
    let lower = raw.to_ascii_lowercase();
    let label = if lower.contains("qwen3-forcedaligner")
        || lower.contains("qwen3-forced-aligner")
        || lower.contains("qwen3_forced_aligner")
        || lower.contains("forcedaligner")
        || lower.contains("forced-aligner")
    {
        if lower.contains("0.6b") {
            "Qwen3-ForcedAligner 0.6B".to_owned()
        } else {
            "Qwen3-ForcedAligner".to_owned()
        }
    } else {
        base_stem.to_owned()
    };
    Some((label, combine_quant_and_format(quant, fmt_tag)))
}

fn format_max_upload_mib_or_human(bytes: u64) -> String {
    const MIB: u64 = 1024 * 1024;
    const GIB: u64 = 1024 * 1024 * 1024;
    if bytes >= GIB && bytes.is_multiple_of(GIB) {
        format!("{} GiB", bytes / GIB)
    } else if bytes >= MIB && bytes.is_multiple_of(MIB) {
        format!("{} MiB", bytes / MIB)
    } else {
        format_bytes_human(bytes)
    }
}

fn build_drawer_view(node: &LocalInferNodeStatus, locale: Locale) -> LocalInferDrawerView {
    let (checked_short, last_checked) = format_checked_timestamps(node.last_checked_at.as_deref());
    let url = node.url.clone().unwrap_or_else(|| "—".to_owned());
    let backend_to_device = match (
        node.runtime
            .as_ref()
            .map(|r| r.backend.trim())
            .filter(|b| !b.is_empty()),
        node.device.as_deref(),
    ) {
        (Some(b), Some(d)) => format!("{b} → {d}"),
        (Some(b), None) => b.to_owned(),
        (None, Some(d)) => d.to_owned(),
        (None, None) => "—".to_owned(),
    };
    let rt: Option<&LocalInferRuntimeParams> = node.runtime.as_ref();
    let load_policy = locale.fmt_li_load_policy(
        rt.map(|r| r.preload),
        node.models_loaded,
        node.online,
    );
    let idle_unload = rt
        .map(|r| locale.fmt_li_idle_unload(r.idle_unload_sec))
        .unwrap_or_else(|| "—".to_owned());
    let threads = rt
        .map(|r| locale.fmt_li_threads(&r.backend, r.threads))
        .unwrap_or_else(|| "—".to_owned());
    let concurrency = locale.fmt_li_concurrency_cap(node.max_queue_size);
    let max_upload = rt
        .filter(|r| r.max_upload_bytes > 0)
        .map(|r| format_max_upload_mib_or_human(r.max_upload_bytes))
        .unwrap_or_else(|| "—".to_owned());
    let upload_timeout = rt
        .filter(|r| r.upload_timeout_sec > 0)
        .map(|r| format!("{} s", r.upload_timeout_sec))
        .unwrap_or_else(|| "—".to_owned());
    let auto_download = rt
        .map(|r| locale.fmt_li_auto_download(r.auto_download))
        .unwrap_or_else(|| "—".to_owned());

    let aligner = node.aligner_backend.clone().unwrap_or_else(|| {
        if node.online {
            locale.t().local_infer_stage_badge_disabled.to_owned()
        } else {
            "—".to_owned()
        }
    });

    LocalInferDrawerView {
        runtime: LocalInferRuntimeView {
            checked_short,
            url,
            backend_to_device,
            load_policy,
            idle_unload,
            threads,
            concurrency,
            max_upload,
            upload_timeout,
            auto_download,
            last_checked,
        },
        models: LocalInferModelsView {
            asr: node.asr_backend.clone().unwrap_or_else(|| "—".to_owned()),
            diarizer: node
                .diarizer_backend
                .clone()
                .unwrap_or_else(|| "—".to_owned()),
            aligner,
        },
    }
}

fn build_stages_for_node(node: &LocalInferNodeStatus, locale: Locale) -> Vec<LocalInferStageBadge> {
    let t = locale.t();
    let (asr_model, asr_sub) = parse_asr_model_short(node.asr_backend.as_deref());
    let diar_opt = parse_diar_model_short(node.diarizer_backend.as_deref(), locale);
    let aligner_opt = parse_aligner_model_short(node.aligner_backend.as_deref());

    if !node.online && !node.paused {
        let offline_diar = diar_opt
            .map(|(m, _)| m)
            .unwrap_or_else(|| locale.fmt_li_native_diarizer().to_owned());
        let offline_aligner = aligner_opt
            .map(|(m, _)| m)
            .unwrap_or_else(|| "Qwen3-ForcedAligner".to_owned());
        return vec![
            LocalInferStageBadge {
                head_title: t.local_infer_stage_asr,
                head_badge: t.local_infer_stage_badge_offline.to_owned(),
                model_label: asr_model,
                sub_label: None,
                state: LocalInferStageState::Offline,
            },
            LocalInferStageBadge {
                head_title: t.local_infer_stage_diar,
                head_badge: t.local_infer_stage_badge_offline.to_owned(),
                model_label: offline_diar,
                sub_label: None,
                state: LocalInferStageState::Offline,
            },
            LocalInferStageBadge {
                head_title: t.local_infer_stage_aligner,
                head_badge: t.local_infer_stage_badge_offline.to_owned(),
                model_label: offline_aligner,
                sub_label: None,
                state: LocalInferStageState::Offline,
            },
        ];
    }

    let is_resident = node.online && (node.models_loaded || node.active_jobs > 0);
    let core_state = if is_resident {
        LocalInferStageState::Loaded
    } else {
        LocalInferStageState::Sleeping
    };
    let core_badge = if !node.online && node.paused {
        t.local_infer_stage_badge_paused.to_owned()
    } else if is_resident {
        t.local_infer_stage_badge_loaded.to_owned()
    } else {
        t.local_infer_stage_badge_sleep.to_owned()
    };

    let diar_stage = match diar_opt {
        Some((diar_model, diar_sub)) => LocalInferStageBadge {
            head_title: t.local_infer_stage_diar,
            head_badge: core_badge.clone(),
            model_label: diar_model,
            sub_label: diar_sub,
            state: core_state,
        },
        None => LocalInferStageBadge {
            head_title: t.local_infer_stage_diar,
            head_badge: t.local_infer_stage_badge_disabled.to_owned(),
            model_label: "—".to_owned(),
            sub_label: None,
            state: LocalInferStageState::Disabled,
        },
    };

    let aligner_stage = match aligner_opt {
        Some((aligner_model, aligner_sub)) => LocalInferStageBadge {
            head_title: t.local_infer_stage_aligner,
            head_badge: core_badge.clone(),
            model_label: aligner_model,
            sub_label: aligner_sub,
            state: core_state,
        },
        None => LocalInferStageBadge {
            head_title: t.local_infer_stage_aligner,
            head_badge: t.local_infer_stage_badge_disabled.to_owned(),
            model_label: "Qwen3-ForcedAligner".to_owned(),
            sub_label: None,
            state: LocalInferStageState::Disabled,
        },
    };

    vec![
        LocalInferStageBadge {
            head_title: t.local_infer_stage_asr,
            head_badge: core_badge,
            model_label: asr_model,
            sub_label: asr_sub,
            state: core_state,
        },
        diar_stage,
        aligner_stage,
    ]
}

fn build_slot_cells(active_jobs: usize, queued_jobs: usize, max_queue_size: usize) -> Vec<LocalInferSlotCell> {
    let mut cells = Vec::with_capacity(1 + max_queue_size.min(4));
    cells.push(if active_jobs > 0 {
        LocalInferSlotCell::Active
    } else {
        LocalInferSlotCell::Empty
    });
    let shown_queue_cells = max_queue_size.min(4);
    for idx in 0..shown_queue_cells {
        cells.push(if idx < queued_jobs {
            LocalInferSlotCell::Queued
        } else {
            LocalInferSlotCell::Empty
        });
    }
    cells
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct LocalInferPanelState {
    expanded: bool,
    next_seq: u64,
    active_seq: Option<u64>,
    active_stale: bool,
    active_manual: bool,
    active_ctx: Option<ProbeContext>,
    next_control_seq: u64,
    active_control: Option<(u64, LocalInferControlAction, ProbeContext)>,
    displayed_ctx: Option<ProbeContext>,
    snapshot: Option<ServerOpsOutcome>,
}

impl LocalInferPanelState {
    pub fn is_expanded(&self) -> bool {
        self.expanded
    }

    pub fn set_expanded(&mut self, expanded: bool) {
        self.expanded = expanded;
    }

    pub fn toggle_expanded(&mut self) {
        self.expanded = !self.expanded;
    }

    pub fn is_refreshing(&self) -> bool {
        self.active_seq.is_some()
    }

    pub fn is_manual_refreshing(&self) -> bool {
        self.active_seq.is_some() && self.active_manual
    }

    pub fn is_controlling(&self) -> bool {
        self.active_control.is_some()
    }

    pub fn active_control_action(&self) -> Option<LocalInferControlAction> {
        self.active_control.as_ref().map(|(_, act, _)| *act)
    }

    pub fn begin_control(
        &mut self,
        action: LocalInferControlAction,
        ctx: ProbeContext,
    ) -> Option<u64> {
        if self.active_control.is_some() {
            return None;
        }
        self.next_control_seq = self.next_control_seq.wrapping_add(1);
        let seq = self.next_control_seq;
        self.active_control = Some((seq, action, ctx));
        // Any concurrent read-only poll in flight predates this mutation.
        if self.active_seq.is_some() {
            self.active_stale = true;
        }
        Some(seq)
    }

    pub fn finish_control(
        &mut self,
        seq: u64,
        current_ctx: &ProbeContext,
        outcome: &LocalInferControlOutcome,
    ) -> Option<LocalInferControlAction> {
        let (active_seq, action, ctrl_ctx) = self.active_control.as_ref().cloned()?;
        if active_seq != seq {
            return None;
        }
        self.active_control = None;
        if &ctrl_ctx != current_ctx {
            return None;
        }
        if let LocalInferControlOutcome::Ok {
            paused,
            unloaded,
            local_infer,
            ..
        } = outcome
        {
            if let Some(next_node) = local_infer {
                match &mut self.snapshot {
                    Some(ServerOpsOutcome::Available { status }) => {
                        status.local_infer = Some(next_node.as_ref().clone());
                    }
                    _ => {
                        self.snapshot = Some(ServerOpsOutcome::Available {
                            status: Box::new(ServerOpsStatus {
                                asr_configured: true,
                                asr_backend: "local_infer".to_owned(),
                                voiceprint_enabled: false,
                                local_infer: Some(next_node.as_ref().clone()),
                            }),
                        });
                    }
                }
                self.displayed_ctx = Some(current_ctx.clone());
            } else if let Some(ServerOpsOutcome::Available { status }) = &mut self.snapshot
                && let Some(node) = &mut status.local_infer
            {
                if let Some(p) = paused {
                    node.paused = *p;
                    if !*p {
                        node.paused_at = None;
                        node.pause_reason = None;
                    }
                }
                if *unloaded == Some(true) || action == LocalInferControlAction::Unload {
                    node.models_loaded = false;
                }
            }
        }
        Some(action)
    }

    pub fn begin_refresh(&mut self, ctx: ProbeContext, manual: bool) -> Option<u64> {
        if self.active_seq.is_some() {
            return None;
        }
        self.next_seq = self.next_seq.wrapping_add(1);
        let seq = self.next_seq;
        self.active_seq = Some(seq);
        self.active_stale = false;
        self.active_manual = manual;
        self.active_ctx = Some(ctx);
        Some(seq)
    }

    pub fn finish_refresh(
        &mut self,
        seq: u64,
        current_ctx: &ProbeContext,
        report: &ServerOpsReport,
    ) -> bool {
        if self.active_seq != Some(seq) {
            return false;
        }
        self.active_seq = None;
        self.active_manual = false;
        let probe_ctx = self.active_ctx.take();
        let was_stale = std::mem::replace(&mut self.active_stale, false);
        if was_stale || probe_ctx.as_ref() != Some(current_ctx) {
            return false;
        }
        self.displayed_ctx = Some(current_ctx.clone());
        self.snapshot = Some(report.outcome.clone());
        true
    }

    /// Hydrates the panel directly from a completed `Test Connection` report so the card updates
    /// immediately without an extra HTTP roundtrip.
    pub fn apply_connection_report(
        &mut self,
        current_ctx: &ProbeContext,
        report: &ServerConnectionReport,
    ) {
        let outcome = match &report.status {
            ConnectionCheckStatus::Connected { .. } => match report.capabilities.as_ref() {
                Some(caps) => ServerOpsOutcome::Available {
                    status: Box::new(caps.to_ops_status()),
                },
                None => ServerOpsOutcome::LegacyServer,
            },
            ConnectionCheckStatus::AuthFailed { status } => {
                ServerOpsOutcome::AuthFailed { status: *status }
            }
            ConnectionCheckStatus::NotHeardServer { status, detail } => {
                ServerOpsOutcome::NotHeardServer {
                    status: *status,
                    detail: detail.clone(),
                }
            }
            ConnectionCheckStatus::Unreachable { detail } => ServerOpsOutcome::Unreachable {
                detail: detail.clone(),
            },
            ConnectionCheckStatus::InvalidConfig { detail } => ServerOpsOutcome::InvalidConfig {
                detail: detail.clone(),
            },
        };
        if self.active_seq.is_some() {
            self.active_stale = true;
        }
        self.displayed_ctx = Some(current_ctx.clone());
        self.snapshot = Some(outcome);
    }

    pub fn invalidate(&mut self) -> bool {
        let had_snapshot = self.snapshot.take().is_some();
        self.displayed_ctx = None;
        let had_control = self.active_control.take().is_some();
        let had_valid_active = self.active_seq.is_some() && !self.active_stale;
        if self.active_seq.is_some() {
            self.active_stale = true;
        }
        had_snapshot || had_valid_active || had_control
    }

    pub fn reconcile_context(&mut self, current_ctx: &ProbeContext) -> bool {
        let active_mismatch = self.active_seq.is_some()
            && !self.active_stale
            && self.active_ctx.as_ref() != Some(current_ctx);
        let control_mismatch = self
            .active_control
            .as_ref()
            .is_some_and(|(_, _, ctx)| ctx != current_ctx);
        let display_mismatch =
            self.snapshot.is_some() && self.displayed_ctx.as_ref() != Some(current_ctx);
        if active_mismatch || control_mismatch || display_mismatch {
            self.invalidate()
        } else {
            false
        }
    }

    /// Automatic background polling is strictly gated on clean, saved server credentials so typing
    /// in the Server URL or Token inputs never sends background requests to an unconfirmed host.
    pub fn should_auto_poll(
        &self,
        form: &SettingsFormState,
        status: &RuntimeStatusSnapshot,
    ) -> bool {
        !self.is_refreshing()
            && !self.is_controlling()
            && !draft_has_unsaved_credential_edits(form)
            && effective_server_url_for_ui(&form.draft, status).is_some()
    }

    #[allow(clippy::too_many_arguments)]
    fn inactive_card(
        mode: LocalInferVisualMode,
        pill_tone: LocalInferPillTone,
        pill_has_dot: bool,
        status_pill_text: String,
        refresh_button_label: &'static str,
        refresh_enabled: bool,
        toggle_expand_label: &'static str,
        info_title: Option<String>,
        info_hint: Option<String>,
        locale: Locale,
    ) -> LocalInferCardPresentation {
        let t = locale.t();
        LocalInferCardPresentation {
            mode,
            pill_tone,
            pill_has_dot,
            status_pill_text,
            device_badge: None,
            source_badge: None,
            cloud_asr_badge: None,
            slot_cells: Vec::new(),
            slot_summary: None,
            slot_saturated: false,
            checked_short: None,
            show_pause_resume: false,
            is_paused: false,
            pause_resume_label: t.local_infer_btn_pause,
            pause_resume_enabled: false,
            show_unload: false,
            unload_label: t.local_infer_btn_unload,
            unload_enabled: false,
            refresh_button_label,
            refresh_enabled,
            can_expand: false,
            expanded: false,
            toggle_expand_label,
            stages: Vec::new(),
            offline_error_title: None,
            offline_error_detail: None,
            offline_reassurance: None,
            info_title,
            info_hint,
            is_error_card: false,
            drawer: None,
        }
    }

    pub fn presentation(
        &self,
        form: &SettingsFormState,
        status: &RuntimeStatusSnapshot,
        locale: Locale,
    ) -> LocalInferCardPresentation {
        let t = locale.t();
        let has_url = effective_server_url_for_ui(&form.draft, status).is_some();
        let toggle_expand_label = if self.expanded {
            t.local_infer_collapse_params
        } else {
            t.local_infer_expand_params
        };
        let busy_btn = self.is_manual_refreshing();
        let can_refresh = !self.is_refreshing() && !self.is_controlling();

        if !has_url {
            return Self::inactive_card(
                LocalInferVisualMode::ServerUnconfigured,
                LocalInferPillTone::Neutral,
                false,
                t.local_infer_pill_no_server.to_owned(),
                t.local_infer_refresh,
                false,
                toggle_expand_label,
                Some(t.local_infer_no_server_hint.to_owned()),
                None,
                locale,
            );
        }

        let Some(ref outcome) = self.snapshot else {
            if self.is_refreshing() {
                return Self::inactive_card(
                    LocalInferVisualMode::CheckingInitial,
                    LocalInferPillTone::Neutral,
                    false,
                    t.local_infer_pill_checking.to_owned(),
                    t.local_infer_refreshing,
                    false,
                    toggle_expand_label,
                    Some(t.local_infer_checking_hint.to_owned()),
                    None,
                    locale,
                );
            }
            if draft_has_unsaved_credential_edits(form) {
                return Self::inactive_card(
                    LocalInferVisualMode::UnsavedCredentials,
                    LocalInferPillTone::Neutral,
                    false,
                    t.local_infer_pill_unsaved.to_owned(),
                    t.local_infer_refresh,
                    can_refresh,
                    toggle_expand_label,
                    Some(t.local_infer_unsaved_creds_hint.to_owned()),
                    None,
                    locale,
                );
            }
            return Self::inactive_card(
                LocalInferVisualMode::CheckingInitial,
                LocalInferPillTone::Neutral,
                false,
                t.local_infer_pill_checking.to_owned(),
                t.local_infer_refresh,
                can_refresh,
                toggle_expand_label,
                Some(t.local_infer_checking_hint.to_owned()),
                None,
                locale,
            );
        };

        match outcome {
            ServerOpsOutcome::Available { status: ops } => Self::present_ops_status(
                ops,
                self.expanded,
                busy_btn,
                can_refresh,
                self.active_control_action(),
                locale,
            ),
            ServerOpsOutcome::LegacyServer => Self::inactive_card(
                LocalInferVisualMode::LegacyServer,
                LocalInferPillTone::Neutral,
                false,
                t.local_infer_pill_legacy.to_owned(),
                if busy_btn {
                    t.local_infer_refreshing
                } else {
                    t.local_infer_refresh
                },
                can_refresh,
                toggle_expand_label,
                Some(t.local_infer_legacy_hint.to_owned()),
                None,
                locale,
            ),
            ServerOpsOutcome::AuthFailed { status: code } => Self::inactive_card(
                LocalInferVisualMode::ServerAuthError,
                LocalInferPillTone::Warn,
                true,
                t.local_infer_pill_auth_err.to_owned(),
                if busy_btn {
                    t.local_infer_refreshing
                } else {
                    t.local_infer_retry_probe
                },
                can_refresh,
                toggle_expand_label,
                Some(locale.fmt_conn_auth_failed(*code)),
                None,
                locale,
            ),
            ServerOpsOutcome::Unreachable { detail } => Self::inactive_card(
                LocalInferVisualMode::ServerUnreachable,
                LocalInferPillTone::Warn,
                true,
                t.local_infer_pill_server_err.to_owned(),
                if busy_btn {
                    t.local_infer_refreshing
                } else {
                    t.local_infer_retry_probe
                },
                can_refresh,
                toggle_expand_label,
                Some(locale.fmt_conn_unreachable(detail)),
                None,
                locale,
            ),
            ServerOpsOutcome::NotHeardServer {
                status: code,
                detail,
            } => {
                let msg = if (500..600).contains(code) {
                    locale.fmt_conn_server_error(*code, detail)
                } else {
                    locale.fmt_conn_not_heard_server(*code, detail)
                };
                Self::inactive_card(
                    LocalInferVisualMode::ServerUnreachable,
                    LocalInferPillTone::Warn,
                    true,
                    t.local_infer_pill_server_err.to_owned(),
                    if busy_btn {
                        t.local_infer_refreshing
                    } else {
                        t.local_infer_retry_probe
                    },
                    can_refresh,
                    toggle_expand_label,
                    Some(msg),
                    None,
                    locale,
                )
            }
            ServerOpsOutcome::InvalidConfig { detail } => Self::inactive_card(
                LocalInferVisualMode::ServerUnreachable,
                LocalInferPillTone::Warn,
                true,
                t.local_infer_pill_no_server.to_owned(),
                if busy_btn {
                    t.local_infer_refreshing
                } else {
                    t.local_infer_refresh
                },
                can_refresh,
                toggle_expand_label,
                Some(locale.fmt_conn_invalid_url(detail)),
                None,
                locale,
            ),
        }
    }

    fn present_ops_status(
        ops: &ServerOpsStatus,
        expanded: bool,
        busy_btn: bool,
        refresh_enabled: bool,
        active_control: Option<LocalInferControlAction>,
        locale: Locale,
    ) -> LocalInferCardPresentation {
        let t = locale.t();
        let toggle_expand_label = if expanded {
            t.local_infer_collapse_params
        } else {
            t.local_infer_expand_params
        };

        let Some(node) = ops.local_infer.as_ref().filter(|n| n.active || n.paused) else {
            let info_title = if ops.asr_configured && !ops.asr_backend.trim().is_empty() {
                t.local_infer_cloud_title
            } else {
                t.local_infer_no_asr_title
            };
            let mut card = Self::inactive_card(
                LocalInferVisualMode::CloudOnly,
                LocalInferPillTone::Neutral,
                false,
                t.local_infer_pill_cloud.to_owned(),
                if busy_btn {
                    t.local_infer_refreshing
                } else {
                    t.local_infer_reprobe
                },
                refresh_enabled,
                toggle_expand_label,
                Some(info_title.to_owned()),
                Some(t.local_infer_cloud_hint.to_owned()),
                locale,
            );
            card.cloud_asr_badge =
                Some(locale.fmt_li_cloud_asr_badge(ops.asr_configured, &ops.asr_backend));
            return card;
        };

        if node.legacy_summary_only {
            let (mode, pill_tone, pill_text, is_error_card) = if node.online {
                (
                    LocalInferVisualMode::LegacyServer,
                    LocalInferPillTone::Ok,
                    t.local_infer_pill_legacy_online,
                    false,
                )
            } else {
                (
                    LocalInferVisualMode::Offline,
                    LocalInferPillTone::Error,
                    t.local_infer_pill_offline,
                    true,
                )
            };
            let mut card = Self::inactive_card(
                mode,
                pill_tone,
                true,
                pill_text.to_owned(),
                if busy_btn {
                    t.local_infer_refreshing
                } else {
                    t.local_infer_refresh
                },
                refresh_enabled,
                toggle_expand_label,
                Some(t.local_infer_legacy_hint.to_owned()),
                None,
                locale,
            );
            card.offline_reassurance = (!node.online).then_some(t.local_infer_offline_reassurance);
            card.is_error_card = is_error_card;
            return card;
        }

        let source_badge = Some(if node.configured {
            t.local_infer_source_configured
        } else {
            t.local_infer_source_discovered
        });
        let drawer = build_drawer_view(node, locale);
        let checked_short = drawer
            .runtime
            .checked_short
            .as_deref()
            .map(|short| locale.fmt_li_checked_short(short));
        let stages = build_stages_for_node(node, locale);

        let is_controlling = active_control.is_some();
        let pause_resume_label = match active_control {
            Some(LocalInferControlAction::Pause) => t.local_infer_pausing,
            Some(LocalInferControlAction::Resume) => t.local_infer_resuming,
            _ if node.paused => t.local_infer_btn_resume,
            _ => t.local_infer_btn_pause,
        };
        let can_unload_now = node.online && node.models_loaded && node.active_jobs == 0;
        let show_unload =
            can_unload_now || active_control == Some(LocalInferControlAction::Unload);
        let unload_label = if active_control == Some(LocalInferControlAction::Unload) {
            t.local_infer_unloading
        } else {
            t.local_infer_btn_unload
        };
        let unload_enabled = can_unload_now && !is_controlling;

        if node.paused {
            let (paused_short, _) = format_checked_timestamps(node.paused_at.as_deref());
            let (slot_cells, slot_summary) = if node.online {
                (
                    build_slot_cells(node.active_jobs, node.queued_jobs, node.max_queue_size),
                    Some(locale.fmt_li_slot_summary(
                        node.active_jobs,
                        node.queued_jobs,
                        node.max_queue_size,
                        false,
                    )),
                )
            } else {
                (Vec::new(), None)
            };
            return LocalInferCardPresentation {
                mode: LocalInferVisualMode::Paused,
                pill_tone: LocalInferPillTone::Warn,
                pill_has_dot: true,
                status_pill_text: t.local_infer_pill_paused.to_owned(),
                device_badge: node.device.as_deref().and_then(format_device_badge),
                source_badge,
                cloud_asr_badge: None,
                slot_cells,
                slot_summary,
                slot_saturated: false,
                checked_short,
                show_pause_resume: true,
                is_paused: true,
                pause_resume_label,
                pause_resume_enabled: !is_controlling,
                show_unload,
                unload_label,
                unload_enabled,
                refresh_button_label: if busy_btn {
                    t.local_infer_refreshing
                } else {
                    t.local_infer_refresh
                },
                refresh_enabled,
                can_expand: true,
                expanded,
                toggle_expand_label,
                stages,
                offline_error_title: None,
                offline_error_detail: None,
                offline_reassurance: None,
                info_title: Some(
                    locale.fmt_li_paused_title(node.pause_reason.as_deref(), paused_short.as_deref()),
                ),
                info_hint: Some(t.local_infer_paused_reassurance.to_owned()),
                is_error_card: false,
                drawer: expanded.then_some(drawer),
            };
        }

        if !node.online {
            let err_detail = truncate_display_text(
                node.last_error
                    .as_deref()
                    .unwrap_or("healthz unreachable"),
                240,
            );
            return LocalInferCardPresentation {
                mode: LocalInferVisualMode::Offline,
                pill_tone: LocalInferPillTone::Error,
                pill_has_dot: true,
                status_pill_text: t.local_infer_pill_offline.to_owned(),
                device_badge: node.device.as_deref().and_then(format_device_badge),
                source_badge,
                cloud_asr_badge: None,
                slot_cells: Vec::new(),
                slot_summary: None,
                slot_saturated: false,
                checked_short,
                show_pause_resume: true,
                is_paused: false,
                pause_resume_label,
                pause_resume_enabled: !is_controlling,
                show_unload: false,
                unload_label,
                unload_enabled: false,
                refresh_button_label: if busy_btn {
                    t.local_infer_refreshing
                } else {
                    t.local_infer_retry_probe
                },
                refresh_enabled,
                can_expand: true,
                expanded,
                toggle_expand_label,
                stages,
                offline_error_title: Some(locale.fmt_li_offline_error_title(node.url.as_deref())),
                offline_error_detail: Some(err_detail),
                offline_reassurance: Some(t.local_infer_offline_reassurance),
                info_title: None,
                info_hint: None,
                is_error_card: true,
                drawer: expanded.then_some(drawer),
            };
        }

        let saturated = node.active_jobs > 0
            && node.max_queue_size > 0
            && node.queued_jobs >= node.max_queue_size;
        let (mode, pill_tone, pill_text) = if saturated {
            (
                LocalInferVisualMode::OnlineSaturated,
                LocalInferPillTone::Warn,
                t.local_infer_pill_saturated,
            )
        } else if node.active_jobs > 0 {
            (
                LocalInferVisualMode::OnlineInferring,
                LocalInferPillTone::Ok,
                t.local_infer_pill_inferring,
            )
        } else if node.models_loaded {
            (
                LocalInferVisualMode::OnlineLoaded,
                LocalInferPillTone::Ok,
                t.local_infer_pill_loaded,
            )
        } else {
            (
                LocalInferVisualMode::OnlineSleeping,
                LocalInferPillTone::Sleep,
                t.local_infer_pill_sleeping,
            )
        };

        let slot_cells = build_slot_cells(node.active_jobs, node.queued_jobs, node.max_queue_size);
        let slot_summary = Some(locale.fmt_li_slot_summary(
            node.active_jobs,
            node.queued_jobs,
            node.max_queue_size,
            saturated,
        ));

        LocalInferCardPresentation {
            mode,
            pill_tone,
            pill_has_dot: true,
            status_pill_text: pill_text.to_owned(),
            device_badge: node.device.as_deref().and_then(format_device_badge),
            source_badge,
            cloud_asr_badge: None,
            slot_cells,
            slot_summary,
            slot_saturated: saturated,
            checked_short,
            show_pause_resume: true,
            is_paused: false,
            pause_resume_label,
            pause_resume_enabled: !is_controlling,
            show_unload,
            unload_label,
            unload_enabled,
            refresh_button_label: if busy_btn {
                t.local_infer_refreshing
            } else {
                t.local_infer_refresh
            },
            refresh_enabled,
            can_expand: true,
            expanded,
            toggle_expand_label,
            stages,
            offline_error_title: None,
            offline_error_detail: None,
            offline_reassurance: None,
            info_title: None,
            info_hint: None,
            is_error_card: false,
            drawer: expanded.then_some(drawer),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum OutboxFlushTone {
    Normal,
    Warning,
    Error,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OutboxFlushDisplay {
    pub tone: OutboxFlushTone,
    pub message: String,
}

impl OutboxFlushDisplay {
    pub fn from_snapshot(snapshot: &OutboxFlushSnapshot, locale: Locale) -> Self {
        if let Some(ref err_kind) = snapshot.error {
            if err_kind == "server_not_configured" {
                return Self {
                    tone: OutboxFlushTone::Warning,
                    message: locale.t().outbox_no_server_hint.to_owned(),
                };
            }
            return Self {
                tone: OutboxFlushTone::Error,
                message: locale.fmt_outbox_flush_error(err_kind),
            };
        }

        if snapshot.permanent_failed > 0 {
            return Self {
                tone: OutboxFlushTone::Error,
                message: locale.fmt_outbox_flush_permanent_failure(
                    snapshot.uploaded,
                    snapshot.permanent_failed,
                    snapshot.retryable_failed,
                ),
            };
        }

        if snapshot.retryable_failed > 0 {
            let is_auth_error = matches!(
                snapshot.last_error_kind.as_deref(),
                Some("http_401_unauthorized" | "http_403_forbidden")
            );
            if is_auth_error {
                return Self {
                    tone: OutboxFlushTone::Error,
                    message: locale
                        .fmt_outbox_flush_auth_failed(snapshot.uploaded, snapshot.retryable_failed),
                };
            }
            return Self {
                tone: OutboxFlushTone::Warning,
                message: locale
                    .fmt_outbox_flush_offline_retry(snapshot.uploaded, snapshot.retryable_failed),
            };
        }

        if snapshot.remaining_failed > 0 {
            return Self {
                tone: OutboxFlushTone::Warning,
                message: locale.fmt_outbox_flush_remaining_failed(
                    snapshot.uploaded,
                    snapshot.remaining_pending,
                    snapshot.remaining_failed,
                ),
            };
        }

        if snapshot.remaining_pending == 0 {
            Self {
                tone: OutboxFlushTone::Normal,
                message: locale.fmt_outbox_flush_complete(snapshot.uploaded),
            }
        } else {
            Self {
                tone: OutboxFlushTone::Normal,
                message: locale.fmt_outbox_flush_remaining_waiting(
                    snapshot.uploaded,
                    snapshot.remaining_pending,
                ),
            }
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum OutboxFlushTransition {
    InProgress {
        display: OutboxFlushDisplay,
        from_tray: bool,
        owns_bottom_bar: bool,
    },
    Finished {
        display: OutboxFlushDisplay,
        from_tray: bool,
        owns_bottom_bar: bool,
    },
    Cleared,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum OutboxFlushPhase {
    Requesting {
        ui_request_id: u64,
        from_tray: bool,
        owns_bottom_bar: bool,
    },
    InFlight {
        from_tray: bool,
        target_trigger_seq: u64,
        uploader_active: bool,
        owns_bottom_bar: bool,
    },
    Completed {
        snapshot: OutboxFlushSnapshot,
        owns_bottom_bar: bool,
    },
    RequestFailed {
        error_raw: String,
    },
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct OutboxFlushUiState {
    next_ui_request_id: u64,
    phase: Option<OutboxFlushPhase>,
}

impl OutboxFlushUiState {
    pub fn is_active(&self) -> bool {
        matches!(
            self.phase,
            Some(OutboxFlushPhase::Requesting { .. } | OutboxFlushPhase::InFlight { .. })
        )
    }

    pub fn should_show_uploading(&self, status: &RuntimeStatusSnapshot) -> bool {
        self.is_active() || status.outbox_flushing
    }

    pub fn can_trigger_flush(&self, status: &RuntimeStatusSnapshot) -> bool {
        status.server_configured
            && status.outbox_pending > 0
            && !self.is_active()
            && !status.outbox_flushing
    }

    pub fn display_for(
        &self,
        locale: Locale,
        status: &RuntimeStatusSnapshot,
    ) -> Option<OutboxFlushDisplay> {
        let t = locale.t();
        match self.phase.as_ref()? {
            OutboxFlushPhase::Requesting { .. } | OutboxFlushPhase::InFlight { .. } => {
                let message = if status.outbox_flushing {
                    t.feedback_outbox_flush_triggered
                } else {
                    t.feedback_outbox_flush_requested
                };
                Some(OutboxFlushDisplay {
                    tone: OutboxFlushTone::Normal,
                    message: message.to_owned(),
                })
            }
            OutboxFlushPhase::Completed { snapshot, .. } => {
                Some(OutboxFlushDisplay::from_snapshot(snapshot, locale))
            }
            OutboxFlushPhase::RequestFailed { error_raw } => Some(OutboxFlushDisplay {
                tone: OutboxFlushTone::Error,
                message: locale.localize_runtime_error(error_raw),
            }),
        }
    }

    /// Starts a manual outbox flush UI request. Returns `None` when a flush request is already
    /// in flight so rapid/duplicate clicks never spawn overlapping requests or lose state.
    pub fn begin_request(&mut self, from_tray: bool) -> Option<u64> {
        if let Some(
            OutboxFlushPhase::Requesting {
                from_tray: active_from_tray,
                owns_bottom_bar,
                ..
            }
            | OutboxFlushPhase::InFlight {
                from_tray: active_from_tray,
                owns_bottom_bar,
                ..
            },
        ) = self.phase.as_mut()
        {
            if from_tray {
                *active_from_tray = true;
            }
            *owns_bottom_bar = true;
            return None;
        }
        self.next_ui_request_id = self.next_ui_request_id.wrapping_add(1).max(1);
        let ui_request_id = self.next_ui_request_id;
        self.phase = Some(OutboxFlushPhase::Requesting {
            ui_request_id,
            from_tray,
            owns_bottom_bar: true,
        });
        Some(ui_request_id)
    }

    fn complete_request(
        &mut self,
        from_tray: bool,
        owns_bottom_bar: bool,
        snapshot: OutboxFlushSnapshot,
        locale: Locale,
    ) -> OutboxFlushTransition {
        let display = OutboxFlushDisplay::from_snapshot(&snapshot, locale);
        let unresolved = display.tone != OutboxFlushTone::Normal;
        self.phase = if owns_bottom_bar {
            Some(OutboxFlushPhase::Completed {
                snapshot,
                owns_bottom_bar: true,
            })
        } else if from_tray && unresolved {
            // Keep tracking background recovery solely so a tray-initiated error/warning can still
            // clear or refresh `last_tray_error` once a retry finishes, without touching the
            // bottom bar.
            Some(OutboxFlushPhase::Completed {
                snapshot,
                owns_bottom_bar: false,
            })
        } else {
            None
        };
        OutboxFlushTransition::Finished {
            display,
            from_tray,
            owns_bottom_bar,
        }
    }

    pub fn on_request_accepted(
        &mut self,
        ui_request_id: u64,
        target_trigger_seq: u64,
        current_status: &RuntimeStatusSnapshot,
        locale: Locale,
    ) -> Option<OutboxFlushTransition> {
        let (from_tray, owns_bottom_bar) = match self.phase {
            Some(OutboxFlushPhase::Requesting {
                ui_request_id: id,
                from_tray,
                owns_bottom_bar,
            }) if id == ui_request_id => (from_tray, owns_bottom_bar),
            _ => return None,
        };

        if !current_status.server_configured {
            self.phase = None;
            return Some(OutboxFlushTransition::Cleared);
        }

        if let Some(last) = current_status.last_outbox_flush.as_ref()
            && last.trigger_seq >= target_trigger_seq
            && !current_status.outbox_flushing
        {
            return Some(self.complete_request(from_tray, owns_bottom_bar, last.clone(), locale));
        }

        self.phase = Some(OutboxFlushPhase::InFlight {
            from_tray,
            target_trigger_seq,
            uploader_active: current_status.outbox_flushing,
            owns_bottom_bar,
        });
        let display = self.display_for(locale, current_status)?;
        Some(OutboxFlushTransition::InProgress {
            display,
            from_tray,
            owns_bottom_bar,
        })
    }

    pub fn on_request_failed(
        &mut self,
        ui_request_id: u64,
        error_raw: String,
        locale: Locale,
    ) -> Option<OutboxFlushTransition> {
        let (from_tray, owns_bottom_bar) = match self.phase {
            Some(OutboxFlushPhase::Requesting {
                ui_request_id: id,
                from_tray,
                owns_bottom_bar,
            }) if id == ui_request_id => (from_tray, owns_bottom_bar),
            _ => return None,
        };
        let display = OutboxFlushDisplay {
            tone: OutboxFlushTone::Error,
            message: locale.localize_runtime_error(&error_raw),
        };
        self.phase = if owns_bottom_bar || from_tray {
            Some(OutboxFlushPhase::RequestFailed { error_raw })
        } else {
            None
        };
        Some(OutboxFlushTransition::Finished {
            display,
            from_tray,
            owns_bottom_bar,
        })
    }

    pub fn reconcile_status(
        &mut self,
        status: &RuntimeStatusSnapshot,
        locale: Locale,
    ) -> Option<OutboxFlushTransition> {
        let phase = self.phase.clone()?;
        match phase {
            OutboxFlushPhase::Requesting {
                from_tray,
                owns_bottom_bar,
                ..
            } => {
                if !status.server_configured {
                    self.phase = None;
                    return Some(OutboxFlushTransition::Cleared);
                }
                if status.outbox_flushing {
                    let display = self.display_for(locale, status)?;
                    return Some(OutboxFlushTransition::InProgress {
                        display,
                        from_tray,
                        owns_bottom_bar,
                    });
                }
                None
            }
            OutboxFlushPhase::InFlight {
                from_tray,
                target_trigger_seq,
                uploader_active,
                owns_bottom_bar,
            } => {
                if !status.server_configured {
                    self.phase = None;
                    return Some(OutboxFlushTransition::Cleared);
                }
                if let Some(last) = status.last_outbox_flush.as_ref()
                    && last.trigger_seq >= target_trigger_seq
                    && !status.outbox_flushing
                {
                    return Some(self.complete_request(
                        from_tray,
                        owns_bottom_bar,
                        last.clone(),
                        locale,
                    ));
                }
                if uploader_active
                    && !status.outbox_flushing
                    && status.outbox_pending == 0
                    && status.last_outbox_flush.is_none()
                {
                    let synthetic = OutboxFlushSnapshot {
                        seq: 0,
                        trigger_seq: target_trigger_seq,
                        ignore_backoff: true,
                        attempted: 0,
                        uploaded: 0,
                        deduplicated: 0,
                        retryable_failed: 0,
                        permanent_failed: 0,
                        remaining_pending: 0,
                        remaining_failed: status.outbox_failed,
                        completed_at: String::new(),
                        last_error_kind: None,
                        error: None,
                    };
                    return Some(self.complete_request(
                        from_tray,
                        owns_bottom_bar,
                        synthetic,
                        locale,
                    ));
                }
                if status.outbox_flushing && !uploader_active {
                    self.phase = Some(OutboxFlushPhase::InFlight {
                        from_tray,
                        target_trigger_seq,
                        uploader_active: true,
                        owns_bottom_bar,
                    });
                    let display = self.display_for(locale, status)?;
                    return Some(OutboxFlushTransition::InProgress {
                        display,
                        from_tray,
                        owns_bottom_bar,
                    });
                }
                None
            }
            OutboxFlushPhase::Completed {
                snapshot,
                owns_bottom_bar,
            } => {
                if let Some(newer) = status.last_outbox_flush.as_ref()
                    && newer.seq > snapshot.seq
                    && !status.outbox_flushing
                {
                    let display = OutboxFlushDisplay::from_snapshot(newer, locale);
                    let unresolved = display.tone != OutboxFlushTone::Normal;
                    self.phase = if owns_bottom_bar {
                        Some(OutboxFlushPhase::Completed {
                            snapshot: newer.clone(),
                            owns_bottom_bar: true,
                        })
                    } else if unresolved {
                        Some(OutboxFlushPhase::Completed {
                            snapshot: newer.clone(),
                            owns_bottom_bar: false,
                        })
                    } else {
                        None
                    };
                    return Some(OutboxFlushTransition::Finished {
                        display,
                        from_tray: false,
                        owns_bottom_bar,
                    });
                }
                None
            }
            OutboxFlushPhase::RequestFailed { .. } => {
                if let Some(newer) = status.last_outbox_flush.as_ref()
                    && newer.remaining_pending == 0
                    && newer.remaining_failed == 0
                    && newer.permanent_failed == 0
                    && newer.retryable_failed == 0
                    && newer.error.is_none()
                    && !status.outbox_flushing
                {
                    self.phase = None;
                    return Some(OutboxFlushTransition::Cleared);
                }
                None
            }
        }
    }

    /// Relinquishes Settings bottom-bar ownership when an unrelated action writes its own
    /// feedback. Completed/failed flush states are cleared immediately so subsequent automatic
    /// background flushes cannot reclaim the bottom bar; in-flight requests continue tracking
    /// button / uploading state without overwriting the bottom bar upon completion.
    pub fn relinquish_bottom_bar(&mut self) {
        match self.phase.as_mut() {
            Some(
                OutboxFlushPhase::Requesting {
                    owns_bottom_bar, ..
                }
                | OutboxFlushPhase::InFlight {
                    owns_bottom_bar, ..
                },
            ) => {
                *owns_bottom_bar = false;
            }
            Some(OutboxFlushPhase::Completed { .. } | OutboxFlushPhase::RequestFailed { .. }) => {
                self.phase = None;
            }
            None => {}
        }
    }

    pub fn clear_completed(&mut self) {
        if matches!(
            self.phase,
            Some(OutboxFlushPhase::Completed { .. } | OutboxFlushPhase::RequestFailed { .. })
        ) {
            self.phase = None;
        }
    }
}

/// Resolves the raw Server URL for Settings actions (`Test Connection` and `Open Web Console`):
/// prefers the current unsaved draft input, falling back to the runtime URL only when a CLI/env
/// override is active and the disk-backed form field is empty.
pub fn effective_server_url_for_ui(
    draft: &SettingsDraft,
    status: &RuntimeStatusSnapshot,
) -> Option<String> {
    if !draft.server_url.trim().is_empty() {
        Some(draft.server_url.clone())
    } else if status.server_url_override_active {
        status
            .server_url
            .clone()
            .filter(|u| !u.trim().is_empty())
    } else {
        None
    }
}

/// Returns the validated, normalized HTTP(S) Web Console URL for the Settings window,
/// or `None` when empty or invalid.
pub fn validated_web_console_url_for_settings(
    draft: &SettingsDraft,
    status: &RuntimeStatusSnapshot,
) -> Option<String> {
    let raw = effective_server_url_for_ui(draft, status)?;
    crate::platform::normalize_user_http_url(&raw).ok()
}

/// Returns the validated, normalized HTTP(S) Web Console URL from the runtime status snapshot,
/// or `None` when unset or invalid.
pub fn validated_web_console_url_for_status(status: &RuntimeStatusSnapshot) -> Option<String> {
    let raw = status.server_url.as_deref()?;
    crate::platform::normalize_user_http_url(raw).ok()
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StatusTone {
    Idle,
    Standby,
    Recording,
    Warning,
}

pub fn server_setup_complete(status: &RuntimeStatusSnapshot) -> bool {
    status.server_configured && status.auth_token_configured
}

/// Returns `true` when the Settings UI draft currently targets a loopback server URL and the
/// runtime has discovered a local `0600` loopback token. Editing the draft URL to a remote host
/// or clearing it immediately disables the "auto-discovered local token" label/placeholder.
pub fn draft_uses_discovered_loopback_token(
    draft: &SettingsDraft,
    status: &RuntimeStatusSnapshot,
) -> bool {
    status.loopback_token_discovered
        && effective_server_url_for_ui(draft, status)
            .as_deref()
            .is_some_and(heard_recorder::cli::is_loopback_server_url)
}

/// Resolves the probe token when the user clicked "Clear Token" (`TokenEditAction::ClearExplicitly`)
/// before testing a connection: remote URLs probe unauthenticated (`None`), while loopback URLs
/// fall back to any verified local `0600` token (matching what saving the cleared config does).
pub fn resolve_clear_explicitly_probe_token(
    raw_url: &str,
    data_dir: &std::path::Path,
) -> Option<String> {
    heard_recorder::cli::discover_loopback_auth_token(raw_url, data_dir)
}

/// Returns `true` when macOS automatic capture is paused waiting for recording permission.
pub fn is_waiting_for_macos_tcc(status: &RuntimeStatusSnapshot) -> bool {
    let is_recording = matches!(status.state.as_str(), "recording" | "recovering_tap");
    status.auto_detect
        && !is_recording
        && status
            .macos_tcc
            .as_ref()
            .is_some_and(|t| !t.is_auto_capture_ready())
}

/// Opens Settings on launch when forced by CLI flag, when server setup is incomplete, or when
/// microphone permission / device readiness is not yet complete (intentionally NOT gated on
/// `auto_done` so users who deliberately disable `auto_detect` are not harassed on every launch).
pub fn should_open_settings_on_launch(
    force_open: bool,
    status: &RuntimeStatusSnapshot,
) -> bool {
    let initial_checklist = OnboardingChecklistState::from_status(status);
    force_open || !initial_checklist.server_done || !initial_checklist.mic_done
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct OnboardingChecklistState {
    pub server_done: bool,
    pub mic_done: bool,
    pub mic_denied: bool,
    pub mic_unavailable: bool,
    pub auto_done: bool,
}

impl OnboardingChecklistState {
    pub fn from_status(status: &RuntimeStatusSnapshot) -> Self {
        let server_done = server_setup_complete(status);
        let mic_unavailable = status.is_microphone_unavailable();
        let mic_done = !mic_unavailable
            && status
                .macos_tcc
                .as_ref()
                .map(|t| t.microphone_authorized)
                .unwrap_or(true);
        let mic_denied = status
            .macos_tcc
            .as_ref()
            .is_some_and(|t| !t.microphone_authorized && t.microphone_status != "Not Determined");
        let auto_done = status.auto_detect;
        Self {
            server_done,
            mic_done,
            mic_denied,
            mic_unavailable,
            auto_done,
        }
    }

    pub fn is_complete(self) -> bool {
        self.server_done && self.mic_done && self.auto_done
    }
}

pub fn onboarding_auto_step_desc(
    status: &RuntimeStatusSnapshot,
    locale: Locale,
) -> &'static str {
    let t = locale.t();
    if status.is_microphone_unavailable() {
        if status.auto_detect {
            t.setup_step_auto_paused_desc
        } else {
            t.setup_step_auto_unavailable_desc
        }
    } else {
        t.setup_step_auto_desc
    }
}

pub fn missing_mic_settings_pane(
    status: &RuntimeStatusSnapshot,
) -> crate::platform::SystemSettingsPane {
    if status.macos_tcc.is_none() {
        crate::platform::SystemSettingsPane::SystemAudioRecording
    } else {
        crate::platform::SystemSettingsPane::Microphone
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct AutoDetectCardPresentation {
    pub description: &'static str,
    pub is_warning: bool,
    pub show_mic_recovery_actions: bool,
}

pub fn auto_detect_card_presentation(
    status: &RuntimeStatusSnapshot,
    locale: Locale,
) -> AutoDetectCardPresentation {
    let t = locale.t();
    let is_recording = matches!(status.state.as_str(), "recording" | "recovering_tap");
    if status.is_microphone_unavailable() {
        if is_recording {
            return AutoDetectCardPresentation {
                description: t.auto_record_recording_mic_interrupted_desc,
                is_warning: true,
                show_mic_recovery_actions: true,
            };
        }
        return AutoDetectCardPresentation {
            description: if status.auto_detect {
                t.auto_record_on_mic_unavailable_desc
            } else {
                t.auto_record_off_mic_unavailable_desc
            },
            is_warning: true,
            show_mic_recovery_actions: true,
        };
    }
    if status.auto_detect {
        if !is_recording
            && status
                .macos_tcc
                .as_ref()
                .is_some_and(|t| !t.is_auto_capture_ready())
        {
            return AutoDetectCardPresentation {
                description: t.auto_record_on_waiting_tcc_desc,
                is_warning: true,
                show_mic_recovery_actions: false,
            };
        }
        AutoDetectCardPresentation {
            description: t.auto_record_on_desc,
            is_warning: false,
            show_mic_recovery_actions: false,
        }
    } else if is_recording {
        AutoDetectCardPresentation {
            description: t.auto_record_off_while_recording_desc,
            is_warning: true,
            show_mic_recovery_actions: false,
        }
    } else {
        AutoDetectCardPresentation {
            description: t.auto_record_off_desc,
            is_warning: true,
            show_mic_recovery_actions: false,
        }
    }
}

/// Tracks which uploaded sessions have already triggered a summary-ready desktop notification
/// so the user is notified gently once per completed session without duplicates across polls.
#[derive(Debug, Default, Clone)]
pub struct SummaryReadyNotifierState {
    notified_session_ids: BTreeSet<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SummaryReadyEvent {
    pub session_id: String,
    pub server_url: String,
    pub title: String,
}

impl SummaryReadyNotifierState {
    pub fn observe(&mut self, status: &RuntimeStatusSnapshot) -> Option<SummaryReadyEvent> {
        for rec in &status.recent_uploads {
            if rec.job_status == "done"
                && !rec.summary_ready_notified
                && !self.notified_session_ids.contains(&rec.session_id)
            {
                self.notified_session_ids.insert(rec.session_id.clone());
                let title = rec
                    .summary_title
                    .as_deref()
                    .or(rec.title_hint.as_deref())
                    .filter(|s| !s.trim().is_empty())
                    .unwrap_or(&rec.source_app)
                    .to_owned();
                return Some(SummaryReadyEvent {
                    session_id: rec.session_id.clone(),
                    server_url: rec.server_url.clone(),
                    title,
                });
            }
        }
        None
    }
}

/// Tracks which completed sessions have already triggered the gentle headphone echo tip so
/// repeated status ticks or polls never re-fire the same tip for the same session.
#[derive(Debug, Default, Clone)]
pub struct EchoTipNotifierState {
    notified_session_ids: BTreeSet<String>,
}

#[derive(Debug, Clone, PartialEq)]
pub struct EchoTipEvent {
    pub session_id: String,
    pub title: String,
    pub echo_segments_removed: u32,
    pub echo_bleed_ratio: f64,
}

impl EchoTipNotifierState {
    pub fn observe(&mut self, status: &RuntimeStatusSnapshot) -> Option<EchoTipEvent> {
        for rec in &status.recent_uploads {
            if matches!(rec.job_status.as_str(), "done" | "done_empty")
                && rec.echo_detected
                && !rec.echo_tip_notified
                && !rec.session_id.trim().is_empty()
                && !self.notified_session_ids.contains(&rec.session_id)
            {
                self.notified_session_ids.insert(rec.session_id.clone());
                let title = rec
                    .summary_title
                    .as_deref()
                    .or(rec.title_hint.as_deref())
                    .filter(|s| !s.trim().is_empty())
                    .unwrap_or(&rec.source_app)
                    .to_owned();
                return Some(EchoTipEvent {
                    session_id: rec.session_id.clone(),
                    title,
                    echo_segments_removed: rec.echo_segments_removed,
                    echo_bleed_ratio: rec.echo_bleed_ratio,
                });
            }
        }
        None
    }

    pub fn has_notified(&self, session_id: &str) -> bool {
        self.notified_session_ids.contains(session_id)
    }
}

pub fn latest_ready_summary_for_status(
    status: &RuntimeStatusSnapshot,
) -> Option<SummaryReadyEvent> {
    let rec = status
        .recent_uploads
        .iter()
        .find(|r| r.job_status == "done")?;
    let valid_url = crate::platform::validate_http_url(&rec.server_url).ok()?;
    let title = rec
        .summary_title
        .as_deref()
        .or(rec.title_hint.as_deref())
        .filter(|s| !s.trim().is_empty())
        .unwrap_or(&rec.source_app)
        .to_owned();
    Some(SummaryReadyEvent {
        session_id: rec.session_id.clone(),
        server_url: valid_url,
        title,
    })
}

pub fn format_bytes_human(bytes: u64) -> String {
    const KIB: f64 = 1024.0;
    const MIB: f64 = 1024.0 * 1024.0;
    if (bytes as f64) >= MIB {
        format!("{:.1} MB", (bytes as f64) / MIB)
    } else if (bytes as f64) >= KIB {
        format!("{:.0} KB", (bytes as f64) / KIB)
    } else {
        format!("{bytes} B")
    }
}

/// Structural deduplication key for macOS `set_tray(...)` updates.
/// Used inside `computed(...)` so unchanged ticks never trigger reactive `effect` cleanup.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TrayRenderKey {
    pub locale: Locale,
    pub state: String,
    pub active_meeting_app: Option<String>,
    pub elapsed_whole_secs: Option<u64>,
    pub outbox_pending: usize,
    pub outbox_failed: usize,
    pub outbox_flushing: bool,
    pub active_upload_percent: Option<u8>,
    pub outbox_last_error: Option<String>,
    pub latest_ready_session_id: Option<String>,
    pub latest_ready_title: Option<String>,
    pub has_recent_session: bool,
    pub background_sealing_count: usize,
    pub auto_detect: bool,
    pub capture_unavailable: bool,
    pub waiting_for_macos_tcc: bool,
    pub server_configured: bool,
    pub auth_token_configured: bool,
    pub web_console_available: bool,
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
        locale: Locale,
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
        let ready_summary = latest_ready_summary_for_status(status);
        Self {
            locale,
            state: status.state.clone(),
            active_meeting_app: status.active_meeting_app.clone(),
            elapsed_whole_secs,
            outbox_pending: status.outbox_pending,
            outbox_failed: status.outbox_failed,
            outbox_flushing: status.outbox_flushing,
            active_upload_percent: status.active_upload.as_ref().map(|u| u.percent),
            outbox_last_error: status.outbox_last_error.clone(),
            latest_ready_session_id: ready_summary.as_ref().map(|s| s.session_id.clone()),
            latest_ready_title: ready_summary.map(|s| s.title),
            has_recent_session: status.recent_session.is_some(),
            background_sealing_count: status.background_sealing_count,
            auto_detect: status.auto_detect,
            capture_unavailable: status.is_microphone_unavailable(),
            waiting_for_macos_tcc: is_waiting_for_macos_tcc(status),
            server_configured: status.server_configured,
            auth_token_configured: status.auth_token_configured,
            web_console_available: validated_web_console_url_for_status(status).is_some(),
            settings_open,
            primary_alert_title: primary_alert(&status.alerts)
                .map(|a| localized_alert_display_for_status(a, status, locale).0),
            tray_error: tray_error.map(truncate_tray_error),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TrayPresentation {
    pub is_recording: bool,
    pub needs_server_setup: bool,
    pub capture_unavailable: bool,
    pub waiting_for_macos_tcc: bool,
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
        .or_else(|| {
            alerts
                .iter()
                .find(|a| a.kind == PlatformAlertKind::MicrophoneUnavailable)
        })
        .or_else(|| {
            alerts
                .iter()
                .find(|a| a.kind == PlatformAlertKind::UploadAuthFailed)
        })
        .or_else(|| {
            alerts
                .iter()
                .find(|a| a.kind == PlatformAlertKind::UploadServerOffline)
        })
        .or_else(|| alerts.first())
}

/// Returns `(localized_title, localized_message)` for a recorder platform alert while keeping
/// raw low-level system/driver diagnostic error text intact for `CaptureWarning`.
pub fn localized_alert_display(alert: &PlatformAlert, locale: Locale) -> (String, String) {
    let t = locale.t();
    match alert.kind {
        PlatformAlertKind::MicrophoneUnavailable => (
            t.alert_mic_unavailable_title.to_owned(),
            t.alert_mic_unavailable_message.to_owned(),
        ),
        PlatformAlertKind::UploadAuthFailed => (
            t.alert_upload_auth_failed_title.to_owned(),
            t.alert_upload_auth_failed_message.to_owned(),
        ),
        PlatformAlertKind::UploadServerOffline => (
            t.alert_upload_server_offline_title.to_owned(),
            t.alert_upload_server_offline_message.to_owned(),
        ),
        _ => match locale {
            Locale::En => (alert.title.clone(), alert.message.clone()),
            Locale::ZhCn => match alert.kind {
                PlatformAlertKind::WindowsExtremeLoopbackConflict => (
                    "Windows 录不到对方的声音".to_owned(),
                    "会议正在进行，但两种采集方式都录不到对方的声音（通常是蓝牙耳机切到通话模式导致的）。请改用网页版会议（Chrome / Edge），或换成有线 / USB 耳机。".to_owned(),
                ),
                PlatformAlertKind::MacosTapAllZeroWarning => (
                    "录不到对方的声音".to_owned(),
                    "你的麦克风正常，但系统音频一直是静音，多次重试也没有恢复。请到「系统设置 → 隐私与安全性 → 录屏与系统录音」允许 Heard 录制系统音频，或检查会议软件的声音输出。".to_owned(),
                ),
                PlatformAlertKind::MicrophoneUnavailable => (
                    t.alert_mic_unavailable_title.to_owned(),
                    t.alert_mic_unavailable_message.to_owned(),
                ),
                PlatformAlertKind::UploadAuthFailed => (
                    t.alert_upload_auth_failed_title.to_owned(),
                    t.alert_upload_auth_failed_message.to_owned(),
                ),
                PlatformAlertKind::UploadServerOffline => (
                    t.alert_upload_server_offline_title.to_owned(),
                    t.alert_upload_server_offline_message.to_owned(),
                ),
                PlatformAlertKind::CaptureWarning => {
                    let title = match alert.title.as_str() {
                        "Recording Start Failed" => "开始录音失败".to_owned(),
                        "Capture Start Failed" => "启动音频采集失败".to_owned(),
                        "Standby Pre-Roll Unavailable" => "会议前预录暂不可用".to_owned(),
                        "Auto-Record Promotion Failed" => "自动开始录音失败".to_owned(),
                        "Auto-Record Failed" => "自动录音失败".to_owned(),
                        other => other.to_owned(),
                    };
                    (title, alert.message.clone())
                }
            },
        },
    }
}

/// Status-aware variant of `localized_alert_display`: when `MicrophoneUnavailable` occurs during
/// an active recording (`recording` / `recovering_tap`), surfaces local-mic-interrupted copy
/// instead of "recording can't start".
pub fn localized_alert_display_for_status(
    alert: &PlatformAlert,
    status: &RuntimeStatusSnapshot,
    locale: Locale,
) -> (String, String) {
    let is_recording = matches!(status.state.as_str(), "recording" | "recovering_tap");
    if alert.kind == PlatformAlertKind::MicrophoneUnavailable && is_recording {
        let t = locale.t();
        return (
            t.alert_mic_interrupted_title.to_owned(),
            t.auto_record_recording_mic_interrupted_desc.to_owned(),
        );
    }
    localized_alert_display(alert, locale)
}

impl TrayPresentation {
    pub fn from_status(status: &RuntimeStatusSnapshot, locale: Locale) -> Self {
        Self::from_status_for_os(status, cfg!(target_os = "windows"), None, locale)
    }

    pub fn from_status_for_os(
        status: &RuntimeStatusSnapshot,
        is_windows: bool,
        tray_error: Option<&str>,
        locale: Locale,
    ) -> Self {
        let t = locale.t();
        let state = status.state.as_str();
        let is_recording = matches!(state, "recording" | "recovering_tap");
        let is_standby = state == "standby_preroll";
        let is_sealing = state == "sealing";
        let mic_unavailable = status.is_microphone_unavailable();
        let capture_unavailable = mic_unavailable;
        let waiting_for_macos_tcc = is_waiting_for_macos_tcc(status);
        let elapsed = format_elapsed_mmss(status.recording_duration_sec);
        let top_alert = primary_alert(&status.alerts);
        let top_alert_title = top_alert
            .map(|a| localized_alert_display_for_status(a, status, locale).0)
            .or_else(|| {
                mic_unavailable.then(|| {
                    if is_recording {
                        t.alert_mic_interrupted_title.to_owned()
                    } else {
                        t.alert_mic_unavailable_title.to_owned()
                    }
                })
            });
        let has_warning = top_alert.is_some() || mic_unavailable || waiting_for_macos_tcc;

        let title_runs = if is_recording {
            if is_windows {
                locale.fmt_tray_title_recording_windows(has_warning)
            } else {
                locale.fmt_tray_title_recording_macos(&elapsed, has_warning)
            }
        } else if is_sealing {
            vec![(t.tray_title_sealing.to_owned(), None)]
        } else if has_warning {
            vec![("⚠".to_owned(), Some(TRAY_AMBER_HEX))]
        } else {
            Vec::new()
        };

        let status_menu_label = if is_recording {
            locale.fmt_tray_status_recording(
                state == "recovering_tap",
                &elapsed,
                status.active_meeting_app.as_deref(),
            )
        } else if is_sealing {
            t.tray_status_sealing.to_owned()
        } else if mic_unavailable {
            if status.auto_detect {
                t.tray_status_mic_unavailable_auto_on.to_owned()
            } else {
                t.tray_status_mic_unavailable_auto_off.to_owned()
            }
        } else if waiting_for_macos_tcc {
            t.tray_status_waiting_tcc.to_owned()
        } else if is_standby {
            t.tray_status_standby.to_owned()
        } else if status.auto_detect {
            t.tray_status_idle.to_owned()
        } else {
            t.tray_status_idle_auto_off.to_owned()
        };

        let outbox_menu_label = locale.fmt_tray_outbox_telemetry(
            status.outbox_pending,
            status.outbox_failed,
            status.background_sealing_count,
            status.outbox_flushing,
            status.active_upload.as_ref().map(|u| u.percent),
            status.outbox_last_error.as_deref(),
        );

        let alert_menu_label = top_alert_title
            .as_deref()
            .map(|title| format!("⚠ {title}"));
        let error_menu_label =
            tray_error.map(|e| locale.fmt_tray_last_error(&truncate_tray_error(e)));

        let mut tooltip_parts = vec![locale.fmt_tray_tooltip_status(&status_menu_label)];
        tooltip_parts.push(outbox_menu_label.clone());
        if let Some(title) = top_alert_title.as_deref() {
            tooltip_parts.push(locale.fmt_tray_tooltip_warning(title));
        } else if waiting_for_macos_tcc {
            tooltip_parts.push(t.tray_tooltip_waiting_tcc.to_owned());
        }
        let tooltip = tooltip_parts.join(" | ");

        let (badge_text, badge_tone) = if is_recording {
            let label = locale.fmt_badge_recording(
                &elapsed,
                status.active_meeting_app.as_deref(),
                has_warning,
            );
            if has_warning {
                (label, StatusTone::Warning)
            } else {
                (label, StatusTone::Recording)
            }
        } else if mic_unavailable {
            (t.badge_mic_unavailable.to_owned(), StatusTone::Warning)
        } else if top_alert.is_some() {
            (t.badge_attention_needed.to_owned(), StatusTone::Warning)
        } else if waiting_for_macos_tcc {
            (t.badge_waiting_tcc.to_owned(), StatusTone::Warning)
        } else if is_standby {
            (t.badge_standby.to_owned(), StatusTone::Standby)
        } else if is_sealing {
            (t.badge_sealing.to_owned(), StatusTone::Standby)
        } else {
            (t.badge_idle.to_owned(), StatusTone::Idle)
        };

        Self {
            is_recording,
            needs_server_setup: !server_setup_complete(status),
            capture_unavailable,
            waiting_for_macos_tcc,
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
    use heard_recorder::runtime::{AudioAppClassification, RuntimeStartupArgs};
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
            ..RecorderConfig::default()
        };

        let baseline = SettingsBaseline::from_config(&persisted);
        let mut draft = SettingsDraft::from_config(&persisted);
        assert!(draft.auth_token_configured);
        assert_eq!(draft.token_action(), TokenEditAction::KeepExisting);
        assert!(!draft.is_dirty(&baseline));

        draft.retain_uploaded = true;
        assert!(draft.is_dirty(&baseline));

        let delta = draft.build_save_delta(&baseline, Locale::En).unwrap();
        assert_eq!(delta.patch.server_url, None);
        assert!(!delta.patch.clear_server_url);
        assert_eq!(delta.patch.auth_token, None);
        assert!(!delta.patch.clear_auth_token);
        assert_eq!(delta.patch.retain_uploaded, Some(true));
        assert_eq!(delta.patch.chunk_secs, None);
    }

    #[test]
    fn late_save_done_receipt_consumes_submitted_token_and_preserves_cli_revocation() {
        let initial = RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: Some("old-tok".to_owned()),
            preroll_secs: 10,
            ..RecorderConfig::default()
        };
        let mut form = SettingsFormState::from_load_result(Ok(initial));

        // User submits a new token.
        form.edit_auth_token_input("submitted-tok".to_owned());
        let SaveRequest::Dispatch {
            seq: seq1,
            delta: delta1,
        } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch");
        };
        assert_eq!(delta1.patch.auth_token.as_deref(), Some("submitted-tok"));

        // Before save_done(seq1) arrives, user edits preroll_secs while CLI revokes token on disk.
        form.edit_preroll_secs("12".to_owned());
        let cli_revoked_disk = RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: None,
            preroll_secs: 10,
            ..RecorderConfig::default()
        };
        assert_eq!(
            form.apply_save_done(seq1, Ok(cli_revoked_disk)),
            SaveDoneOutcome::Idle
        );

        // Post-submit edit (preroll_secs=12) survives, but submitted token was consumed!
        assert_eq!(form.draft.preroll_secs, "12");
        assert!(form.draft.auth_token_input.is_empty());
        assert!(!form.draft.auth_token_configured);

        // Next save only sends preroll_secs=12 and NEVER resurrects submitted-tok.
        let SaveRequest::Dispatch { delta: delta2, .. } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch");
        };
        assert_eq!(delta2.patch.preroll_secs, Some(12));
        assert_eq!(delta2.patch.auth_token, None);
        assert!(!delta2.patch.clear_auth_token);
    }

    #[test]
    fn late_save_done_receipt_refreshes_cli_edits_without_clobbering_them_on_second_save() {
        let initial = RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: Some("tok-1".to_owned()),
            retain_uploaded: false,
            chunk_secs: 60,
            ..RecorderConfig::default()
        };
        let mut form = SettingsFormState::from_load_result(Ok(initial));

        // First save changes only chunk_secs=70.
        form.edit_chunk_secs("70".to_owned());
        let SaveRequest::Dispatch { seq: seq1, .. } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch");
        };

        // While save is in flight, CLI clears URL/token, enables retain_uploaded, adds private app,
        // and user edits preroll_secs=15.
        form.edit_preroll_secs("15".to_owned());
        let disk_after_cli = RecorderConfig {
            server_url: None,
            auth_token: None,
            retain_uploaded: true,
            chunk_secs: 70,
            custom_blacklist: vec!["com.example.private".to_owned()],
            ..RecorderConfig::default()
        };
        assert_eq!(
            form.apply_save_done(seq1, Ok(disk_after_cli)),
            SaveDoneOutcome::Idle
        );

        // Second save only touches preroll_secs=15; URL stays cleared, retain_uploaded stays true,
        // and CLI's private blacklist entry is preserved.
        let SaveRequest::Dispatch { delta: delta2, .. } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch");
        };
        assert_eq!(delta2.patch.preroll_secs, Some(15));
        assert_eq!(delta2.patch.server_url, None);
        assert!(!delta2.patch.clear_server_url);
        assert_eq!(delta2.patch.retain_uploaded, None);
        assert!(delta2.blacklist.is_empty());
    }

    #[test]
    fn fractional_end_grace_secs_roundtrips_without_spurious_dirty_or_patch() {
        let persisted = RecorderConfig {
            end_grace_secs: 15.0000005,
            chunk_secs: 60,
            ..RecorderConfig::default()
        };
        let baseline = SettingsBaseline::from_config(&persisted);
        let mut draft = SettingsDraft::from_config(&persisted);
        assert_eq!(draft.end_grace_secs, "15.0000005");
        assert!(!draft.is_dirty(&baseline));

        draft.chunk_secs = "75".to_owned();
        let delta = draft.build_save_delta(&baseline, Locale::En).unwrap();
        assert_eq!(delta.patch.chunk_secs, Some(75));
        assert_eq!(
            delta.patch.end_grace_secs, None,
            "untouched fractional end_grace_secs must not emit a rounded patch"
        );
    }

    #[test]
    fn empty_server_url_when_already_unset_preserves_untouched_token_and_allows_new_token() {
        let persisted = RecorderConfig {
            server_url: None,
            auth_token: Some("pre-existing-token".to_owned()),
            ..RecorderConfig::default()
        };
        let baseline = SettingsBaseline::from_config(&persisted);

        let mut draft = SettingsDraft::from_config(&persisted);
        draft.retain_uploaded = true;
        let delta = draft.build_save_delta(&baseline, Locale::En).unwrap();
        assert!(!delta.patch.clear_server_url);
        assert!(!delta.patch.clear_auth_token);
        assert_eq!(delta.patch.auth_token, None);

        let mut token_only = SettingsDraft::from_config(&RecorderConfig::default());
        let empty_base = SettingsBaseline::from_config(&RecorderConfig::default());
        token_only.auth_token_input = "new-staged-token".to_owned();
        let tok_delta = token_only.build_save_delta(&empty_base, Locale::En).unwrap();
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
        let err = draft.build_save_delta(&baseline, Locale::En).unwrap_err();
        assert!(err.contains("could not be read"), "unexpected error: {err}");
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
        let replaced = replace_draft.build_save_delta(&baseline, Locale::En).unwrap();
        assert_eq!(replaced.patch.auth_token.as_deref(), Some("new-token-456"));

        let mut clear_draft = SettingsDraft::from_config(&persisted);
        clear_draft.clear_auth_token = true;
        assert_eq!(clear_draft.token_action(), TokenEditAction::ClearExplicitly);
        let cleared = clear_draft.build_save_delta(&baseline, Locale::En).unwrap();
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
        assert!(draft.build_save_delta(&baseline, Locale::En).is_err());

        draft.clear_auth_token = true;
        let ok = draft.build_save_delta(&baseline, Locale::En).unwrap();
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
        assert!(bad_url.build_save_delta(&baseline, Locale::En).is_err());

        let mut bad_preroll = SettingsDraft::from_config(&persisted);
        bad_preroll.preroll_secs = "999".to_owned();
        assert!(bad_preroll.build_save_delta(&baseline, Locale::En).is_err());

        let mut bad_chunk_zero = SettingsDraft::from_config(&persisted);
        bad_chunk_zero.chunk_secs = "0".to_owned();
        assert!(bad_chunk_zero.build_save_delta(&baseline, Locale::En).is_err());

        let mut bad_chunk_huge = SettingsDraft::from_config(&persisted);
        bad_chunk_huge.chunk_secs = "86400".to_owned();
        assert!(bad_chunk_huge.build_save_delta(&baseline, Locale::En).is_err());

        let mut bad_grace = SettingsDraft::from_config(&persisted);
        bad_grace.end_grace_secs = "-5".to_owned();
        assert!(bad_grace.build_save_delta(&baseline, Locale::En).is_err());

        let mut bad_bl = SettingsDraft::from_config(&persisted);
        bad_bl.blacklist_input = "a".repeat(MAX_BLACKLIST_ENTRY_BYTES + 1);
        assert!(bad_bl.add_blacklist_entry(Locale::En).is_err());
    }

    #[test]
    fn settings_draft_blacklist_add_normalize_dedup_and_remove() {
        let persisted = RecorderConfig::default();
        let mut draft = SettingsDraft::from_config(&persisted);

        draft.blacklist_input = "  Com.Spotify.Client  ".to_owned();
        assert_eq!(
            draft.add_blacklist_entry(Locale::En).unwrap(),
            Some("com.spotify.client".to_owned())
        );
        assert!(draft.blacklist_input.is_empty());

        draft.blacklist_input = "com.spotify.client".to_owned();
        assert_eq!(draft.add_blacklist_entry(Locale::En).unwrap(), None);

        draft.blacklist_input = "   ".to_owned();
        assert!(draft.add_blacklist_entry(Locale::En).is_err());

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
    fn macos_tray_key_updates_at_whole_second_granularity_not_250ms_subticks() {
        let mut status = sample_status();
        status.state = "recording".to_owned();
        status.recording_duration_sec = 10.10;
        let k1 = TrayRenderKey::from_state(&status, false, None, false, Locale::En);

        status.recording_duration_sec = 10.85;
        let k2 = TrayRenderKey::from_state(&status, false, None, false, Locale::En);
        assert_eq!(k1, k2, "sub-second ticks should not trigger set_tray");

        status.recording_duration_sec = 11.05;
        let k3 = TrayRenderKey::from_state(&status, false, None, false, Locale::En);
        assert_ne!(k1, k3, "whole-second tick updates macOS menu bar timer");

        let k_zh = TrayRenderKey::from_state(&status, false, None, false, Locale::ZhCn);
        assert_ne!(k3, k_zh, "locale switch must invalidate TrayRenderKey");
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

        let pres = TrayPresentation::from_status_for_os(
            &status,
            false,
            Some("Start failed: mic busy\nstack detail"),
            Locale::En,
        );
        assert_eq!(pres.badge_tone, StatusTone::Warning);
        assert!(pres.badge_text.starts_with("⚠ ● Recording 00:42 · Microsoft Teams"));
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
        let idle_default = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(!idle_default.is_recording);
        assert!(idle_default.title_runs.is_empty());
        assert_eq!(idle_default.status_menu_label, "Status: Idle");
        assert!(idle_default.needs_server_setup);

        status.auto_detect = false;
        let idle = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert_eq!(
            idle.status_menu_label,
            "Status: Idle · automatic recording is off"
        );
        assert!(idle.needs_server_setup);
        assert_eq!(idle.outbox_menu_label, "Upload queue: 0 waiting · 0 failed");
        assert_eq!(idle.alert_menu_label, None);

        status.state = "standby_preroll".to_owned();
        let standby = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(standby.is_standby);
        assert!(standby.title_runs.is_empty());
        assert_eq!(
            standby.status_menu_label,
            "Status: Standing by — meetings are recorded automatically"
        );

        status.state = "recording".to_owned();
        status.active_meeting_app = Some("zoom".to_owned());
        status.recording_duration_sec = 75.9;
        status.outbox_pending = 2;
        status.outbox_failed = 1;
        let rec = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(rec.is_recording);
        assert_eq!(
            rec.title_runs,
            vec![
                ("● ".to_owned(), Some(TRAY_RED_HEX)),
                ("REC 01:15".to_owned(), None),
            ]
        );
        assert_eq!(rec.status_menu_label, "Status: ● Recording 01:15 · Zoom");
        assert_eq!(rec.outbox_menu_label, "Upload queue: 2 waiting · 1 failed");

        status.state = "idle".to_owned();
        status.alerts.push(PlatformAlert {
            kind: PlatformAlertKind::WindowsExtremeLoopbackConflict,
            title: "Windows Audio Loopback Conflict".to_owned(),
            message: "Switch to web meeting client".to_owned(),
            silent_secs: Some(6),
        });
        let alerted = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert_eq!(
            alerted.alert_menu_label.as_deref(),
            Some("⚠ Windows Audio Loopback Conflict")
        );
        assert_eq!(alerted.badge_tone, StatusTone::Warning);
        assert_eq!(
            alerted.title_runs,
            vec![("⚠".to_owned(), Some(TRAY_AMBER_HEX))]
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
        let delta = draft.build_save_delta(&baseline, Locale::En).unwrap();
        assert!(delta.patch.clear_server_url);
        assert_eq!(delta.patch.server_url, None);
    }

    #[test]
    fn tray_presentation_formats_sealing_and_recovering_states() {
        let mut status = sample_status();
        status.state = "recovering_tap".to_owned();
        status.active_meeting_app = Some("feishu".to_owned());
        status.recording_duration_sec = 42.0;
        let recovering = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(recovering.is_recording);
        assert_eq!(
            recovering.status_menu_label,
            "Status: ● Reconnecting audio 00:42 · Feishu / Lark"
        );

        status.state = "sealing".to_owned();
        status.background_sealing_count = 1;
        status.outbox_pending = 3;
        let sealing = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(sealing.is_sealing);
        assert_eq!(sealing.title_runs, vec![("Finishing".to_owned(), None)]);
        assert_eq!(
            sealing.outbox_menu_label,
            "Upload queue: 3 waiting · 0 failed (1 finishing)"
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
        let mut form = SettingsFormState::from_load_result(RecorderConfig::load(&dir));
        form.edit_server_url("http://127.0.0.1:19876".to_owned());
        form.edit_auth_token_input("desktop-secret-token".to_owned());
        form.edit_retain_uploaded(true);
        form.edit_chunk_secs("45".to_owned());
        form.edit_blacklist_input("com.spotify.client".to_owned());
        form.add_blacklist_entry(Locale::En).unwrap();

        let SaveRequest::Dispatch { seq: seq1, delta } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch");
        };
        let saved_snap = runtime.apply_settings_delta(*delta).unwrap().snapshot;
        assert_eq!(
            form.apply_save_done(seq1, RecorderConfig::load(&dir)),
            SaveDoneOutcome::Idle
        );
        assert!(saved_snap.auth_token_configured);
        assert!(saved_snap.retain_uploaded);
        assert_eq!(saved_snap.chunk_secs, 45);
        assert_eq!(saved_snap.custom_blacklist, vec!["com.spotify.client"]);

        let mut reopened = SettingsFormState::from_load_result(RecorderConfig::load(&dir));
        assert!(reopened.draft.auth_token_configured);
        assert_eq!(reopened.draft.server_url, "http://127.0.0.1:19876");
        assert!(reopened.draft.retain_uploaded);
        assert_eq!(reopened.draft.chunk_secs, "45");
        assert_eq!(reopened.draft.custom_blacklist, vec!["com.spotify.client"]);

        reopened.edit_chunk_secs("60".to_owned());
        let SaveRequest::Dispatch { delta: delta2, .. } =
            reopened.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch");
        };
        runtime.apply_settings_delta(*delta2).unwrap();
        let disk_after = RecorderConfig::load(&dir).unwrap();
        assert_eq!(
            disk_after.auth_token.as_deref(),
            Some("desktop-secret-token")
        );
        assert_eq!(disk_after.chunk_secs, 60);

        let live_status = runtime.status_snapshot();
        assert!(live_status.server_configured);
        assert!(live_status.ipc_listening);

        runtime.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn connection_test_state_deduplicates_in_flight_and_formats_all_statuses() {
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("https://heard.example.com".to_owned());
        let form = SettingsFormState::from_load_result(Ok(RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            ..RecorderConfig::default()
        }));
        let ctx = ProbeContext::from_state(&form, &status);

        let mut state = ConnectionTestState::default();
        assert!(!state.is_testing());
        let seq1 = state.begin(ctx.clone()).expect("first test starts");
        assert!(state.is_testing());
        assert_eq!(
            state.begin(ctx.clone()),
            None,
            "double-click while in-flight must be ignored"
        );
        assert_eq!(
            state.finish(
                seq1 + 99,
                &ctx,
                &ServerConnectionReport {
                    normalized_url: Some("https://heard.example.com".to_owned()),
                    status: ConnectionCheckStatus::Connected { latency_ms: 10 },
                    capabilities: None,
                },
                Locale::En,
            ),
            None,
            "stale sequence must be ignored"
        );
        assert!(state.is_testing());

        let connected = state
            .finish(
                seq1,
                &ctx,
                &ServerConnectionReport {
                    normalized_url: Some("https://heard.example.com".to_owned()),
                    status: ConnectionCheckStatus::Connected { latency_ms: 42 },
                    capabilities: None,
                },
                Locale::En,
            )
            .expect("matching sequence completes");
        assert!(!state.is_testing());
        assert_eq!(connected.tone, ConnectionTestTone::Success);
        assert_eq!(connected.message, "Connected (42ms)");
        assert_eq!(
            state.display_for(Locale::ZhCn).unwrap().message,
            "已连接（42ms）"
        );

        let auth_err = ConnectionTestDisplay::from_report(
            &ServerConnectionReport {
                normalized_url: Some("https://heard.example.com".to_owned()),
                status: ConnectionCheckStatus::AuthFailed { status: 401 },
                capabilities: None,
            },
            Locale::En,
        );
        assert_eq!(auth_err.tone, ConnectionTestTone::Error);
        assert_eq!(
            auth_err.message,
            "The server rejected the token (401). Check the access token."
        );

        let srv_err = ConnectionTestDisplay::from_report(
            &ServerConnectionReport {
                normalized_url: Some("https://heard.example.com".to_owned()),
                status: ConnectionCheckStatus::NotHeardServer {
                    status: 503,
                    detail: "/healthz returned HTTP 503".to_owned(),
                },
                capabilities: None,
            },
            Locale::En,
        );
        assert_eq!(srv_err.tone, ConnectionTestTone::Error);
        assert!(srv_err.message.starts_with("Server error (503)"));

        let not_heard = ConnectionTestDisplay::from_report(
            &ServerConnectionReport {
                normalized_url: Some("https://heard.example.com".to_owned()),
                status: ConnectionCheckStatus::NotHeardServer {
                    status: 404,
                    detail: "/healthz returned HTTP 404".to_owned(),
                },
                capabilities: None,
            },
            Locale::En,
        );
        assert!(not_heard.message.starts_with("This address isn't a heard server (404)"));

        let unreach = ConnectionTestDisplay::from_report(
            &ServerConnectionReport {
                normalized_url: Some("https://heard.example.com".to_owned()),
                status: ConnectionCheckStatus::Unreachable {
                    detail: "connection refused".to_owned(),
                },
                capabilities: None,
            },
            Locale::En,
        );
        assert_eq!(unreach.message, "Unreachable: connection refused");

        let invalid = ConnectionTestDisplay::from_report(
            &ServerConnectionReport {
                normalized_url: None,
                status: ConnectionCheckStatus::InvalidConfig {
                    detail: "server_url must start with http:// or https://".to_owned(),
                },
                capabilities: None,
            },
            Locale::En,
        );
        assert!(invalid.message.starts_with("The address isn't valid:"));

        let seq2 = state
            .begin(ctx.clone())
            .expect("second test starts after completion");
        assert!(state.invalidate(), "invalidation clears active display");
        // In-flight guard stays active until probe #2 finishes, preventing overlapping probes.
        assert!(
            state.is_testing(),
            "is_testing must stay true while invalidated probe is still in flight"
        );
        assert!(!state.has_display());
        assert_eq!(
            state.begin(ctx.clone()),
            None,
            "overlapping probe must not start while invalidated probe is still running"
        );
        assert_eq!(
            state.finish(
                seq2,
                &ctx,
                &ServerConnectionReport {
                    normalized_url: Some("https://heard.example.com".to_owned()),
                    status: ConnectionCheckStatus::Connected { latency_ms: 5 },
                    capabilities: None,
                },
                Locale::En,
            ),
            None,
            "invalidated in-flight test must ignore late completion"
        );
        assert!(
            !state.is_testing(),
            "in-flight slot releases once invalidated probe completes"
        );
        assert!(!state.has_display());

        // A fresh probe can now start cleanly.
        let seq3 = state
            .begin(ctx.clone())
            .expect("new probe can start after invalidated probe settles");
        let fresh = state
            .finish(
                seq3,
                &ctx,
                &ServerConnectionReport {
                    normalized_url: Some("https://heard.example.com".to_owned()),
                    status: ConnectionCheckStatus::Connected { latency_ms: 19 },
                    capabilities: None,
                },
                Locale::En,
            )
            .expect("fresh probe result renders");
        assert_eq!(fresh.message, "Connected (19ms)");
    }

    #[test]
    fn save_clearing_override_during_in_flight_probe_discards_delayed_result() {
        // Disk has URL A, startup override has URL B.
        let mut form = SettingsFormState::from_load_result(Ok(RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: Some("tok-a".to_owned()),
            ..RecorderConfig::default()
        }));
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("http://127.0.0.1:19002".to_owned());
        status.server_url_override_active = true;

        // User clears draft input and clicks Test Connection -> probes effective URL B.
        form.edit_server_url(String::new());
        assert_eq!(
            effective_server_url_for_ui(&form.draft, &status).as_deref(),
            Some("http://127.0.0.1:19002")
        );
        let ctx_b = ProbeContext::from_state(&form, &status);
        let mut conn_state = ConnectionTestState::default();
        let seq = conn_state.begin(ctx_b).expect("probe B starts");
        assert!(conn_state.is_testing());

        // Unrelated runtime tick (e.g. outbox count) must NOT invalidate probe B.
        status.outbox_pending = 2;
        assert!(!conn_state.reconcile_context(&ProbeContext::from_state(&form, &status)));
        assert!(conn_state.has_display());

        // While B is in flight, user clicks Save (clearing disk & runtime URL and override).
        let SaveRequest::Dispatch {
            seq: save_seq,
            delta,
        } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch");
        };
        assert!(delta.patch.clear_server_url);
        status.server_configured = false;
        status.server_url = None;
        status.server_url_override_active = false;
        assert_eq!(
            form.apply_save_done(save_seq, Ok(RecorderConfig::default())),
            SaveDoneOutcome::Idle
        );

        let ctx_cleared = ProbeContext::from_state(&form, &status);
        assert!(
            conn_state.reconcile_context(&ctx_cleared),
            "save/snapshot clearing server_url must invalidate in-flight probe"
        );
        assert!(!conn_state.has_display());
        assert!(
            conn_state.is_testing(),
            "in-flight guard stays active until probe B completes"
        );
        assert_eq!(conn_state.begin(ctx_cleared.clone()), None);

        // Delayed response for URL B arrives -> MUST be discarded!
        let late = conn_state.finish(
            seq,
            &ctx_cleared,
            &ServerConnectionReport {
                normalized_url: Some("http://127.0.0.1:19002".to_owned()),
                status: ConnectionCheckStatus::Connected { latency_ms: 41 },
                capabilities: None,
            },
            Locale::En,
        );
        assert_eq!(
            late, None,
            "delayed Connected (41ms) from cleared URL B must be discarded"
        );
        assert!(!conn_state.has_display());
        assert!(!conn_state.is_testing());
    }

    #[test]
    fn auth_token_revision_bump_on_same_server_url_invalidates_in_flight_probe() {
        let form = SettingsFormState::from_load_result(Ok(RecorderConfig {
            server_url: Some("https://heard.example.com".to_owned()),
            auth_token: Some("tok-v1".to_owned()),
            ..RecorderConfig::default()
        }));
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("https://heard.example.com".to_owned());
        status.auth_token_revision = 1;

        let mut conn_state = ConnectionTestState::default();
        let seq = conn_state
            .begin(ProbeContext::from_state(&form, &status))
            .expect("probe starts");
        assert!(conn_state.is_testing());

        // External IPC rotates auth_token on the SAME server_url -> only auth_token_revision bumps.
        status.auth_token_revision = 2;
        let next_ctx = ProbeContext::from_state(&form, &status);
        assert!(
            conn_state.reconcile_context(&next_ctx),
            "auth_token_revision bump on same server_url must invalidate in-flight probe"
        );
        assert!(!conn_state.has_display());
        assert!(
            conn_state.is_testing(),
            "in-flight guard remains held until probe completes"
        );

        let late = conn_state.finish(
            seq,
            &next_ctx,
            &ServerConnectionReport {
                normalized_url: Some("https://heard.example.com".to_owned()),
                status: ConnectionCheckStatus::Connected { latency_ms: 25 },
                capabilities: None,
            },
            Locale::En,
        );
        assert_eq!(
            late, None,
            "delayed probe using previous auth_token must be discarded"
        );
        assert!(!conn_state.is_testing());
        assert!(!conn_state.has_display());
    }

    #[test]
    fn effective_server_url_for_ui_prefers_draft_and_respects_cli_override() {
        let mut status = sample_status();
        let mut draft = SettingsDraft::from_config(&RecorderConfig::default());
        // Zero-choice default prefills http://127.0.0.1:4327.
        assert_eq!(
            effective_server_url_for_ui(&draft, &status).as_deref(),
            Some("http://127.0.0.1:4327")
        );
        assert_eq!(
            validated_web_console_url_for_settings(&draft, &status).as_deref(),
            Some("http://127.0.0.1:4327")
        );

        // Clearing draft without CLI override yields None.
        draft.server_url.clear();
        assert_eq!(effective_server_url_for_ui(&draft, &status), None);
        assert_eq!(validated_web_console_url_for_settings(&draft, &status), None);

        status.server_url = Some("http://127.0.0.1:4327/".to_owned());
        status.server_url_override_active = true;
        assert_eq!(
            effective_server_url_for_ui(&draft, &status).as_deref(),
            Some("http://127.0.0.1:4327/")
        );
        assert_eq!(
            validated_web_console_url_for_settings(&draft, &status).as_deref(),
            Some("http://127.0.0.1:4327")
        );

        // User explicitly typed an unsaved invalid draft URL -> disabled for Open Web Console.
        for bad in [
            "ftp://bad.example.com",
            "not a url",
            "javascript:alert(1)",
            "https://user:pass@heard.example.com",
            "https://heard.example.com\n",
        ] {
            draft.server_url = bad.to_owned();
            assert_eq!(
                validated_web_console_url_for_settings(&draft, &status),
                None,
                "invalid draft URL {bad:?} must disable Open Web Console"
            );
        }

        // User explicitly typed an unsaved valid draft URL -> takes precedence over override.
        draft.server_url = "  https://Draft.Example.com/  ".to_owned();
        assert_eq!(
            validated_web_console_url_for_settings(&draft, &status).as_deref(),
            Some("https://draft.example.com")
        );

        // Without CLI override, clearing the draft field returns None even if old status had a URL.
        draft.server_url.clear();
        status.server_url_override_active = false;
        assert_eq!(effective_server_url_for_ui(&draft, &status), None);
        assert_eq!(validated_web_console_url_for_settings(&draft, &status), None);

        // Status helper rejects invalid URLs and normalizes valid ones.
        status.server_url = Some("ftp://bad.example.com".to_owned());
        assert_eq!(validated_web_console_url_for_status(&status), None);
        status.server_url = Some("https://heard.example.com/".to_owned());
        assert_eq!(
            validated_web_console_url_for_status(&status).as_deref(),
            Some("https://heard.example.com")
        );
    }

    #[test]
    fn preroll_end_grace_and_whitelist_hold_placeholders_match_recorder_defaults() {
        let defaults = RecorderConfig::default();
        assert_eq!(
            DEFAULT_PREROLL_PLACEHOLDER,
            defaults.preroll_secs.to_string()
        );
        assert_eq!(DEFAULT_PREROLL_PLACEHOLDER, "0");
        assert_eq!(
            DEFAULT_END_GRACE_PLACEHOLDER,
            format_grace_secs(defaults.end_grace_secs)
        );
        assert_eq!(DEFAULT_END_GRACE_PLACEHOLDER, "15");
        assert_eq!(
            DEFAULT_WHITELIST_HOLD_PLACEHOLDER,
            defaults.whitelist_trigger_hold_secs.to_string()
        );
        assert_eq!(DEFAULT_WHITELIST_HOLD_PLACEHOLDER, "1");
    }

    #[test]
    fn whitelist_and_builtin_overrides_build_delta_and_survive_concurrent_save_receipt() {
        let initial = RecorderConfig::default();
        let mut form = SettingsFormState::from_load_result(Ok(initial));
        assert!(!form.is_dirty());

        form.edit_whitelist_input("com.Example.Meet".to_owned());
        assert_eq!(
            form.add_whitelist_entry(Locale::En).unwrap().as_deref(),
            Some("com.example.meet")
        );
        assert!(!form.toggle_builtin_meeting_app("discord"));
        assert!(!form.toggle_builtin_blacklist_app("com.spotify.client"));
        form.edit_whitelist_trigger_hold_secs("3".to_owned());
        assert!(form.is_dirty());

        let SaveRequest::Dispatch {
            seq: seq1,
            delta: delta1,
        } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch");
        };
        assert_eq!(delta1.patch.whitelist_trigger_hold_secs, Some(3));
        assert_eq!(delta1.whitelist.added_apps, vec!["com.example.meet"]);
        assert_eq!(delta1.whitelist.disabled_builtin_added, vec!["discord"]);
        assert_eq!(
            delta1.blacklist.disabled_builtin_added,
            vec!["com.spotify.client"]
        );

        // Post-submit edit before save_done arrives must survive reconciliation.
        form.edit_whitelist_input("com.post.submit".to_owned());
        let _ = form.add_whitelist_entry(Locale::En).unwrap();
        let disk_after_seq1 = RecorderConfig {
            meeting_whitelist: vec!["com.example.meet".to_owned()],
            disabled_builtin_meeting_apps: vec!["discord".to_owned()],
            disabled_builtin_blacklist: vec!["com.spotify.client".to_owned()],
            whitelist_trigger_hold_secs: 3,
            ..RecorderConfig::default()
        };
        assert_eq!(
            form.apply_save_done(seq1, Ok(disk_after_seq1)),
            SaveDoneOutcome::Idle
        );
        assert_eq!(
            form.draft.meeting_whitelist,
            vec!["com.example.meet", "com.post.submit"]
        );
        assert_eq!(form.draft.disabled_builtin_meeting_apps, vec!["discord"]);
        assert_eq!(
            form.draft.disabled_builtin_blacklist,
            vec!["com.spotify.client"]
        );
    }

    #[test]
    fn one_click_picker_and_search_filters_handle_conflicts_and_long_names() {
        let mut form = SettingsFormState::from_load_result(Ok(RecorderConfig::default()));

        // Spotify starts as built-in excluded.
        assert_eq!(
            app_rule_membership("com.spotify.client", &form.draft),
            AppRuleMembership::ExcludedBuiltIn
        );
        // Clicking "+ Meeting" on Spotify disables the built-in blacklist override and adds to whitelist.
        let msg = form
            .pick_add_to_meeting_whitelist("com.spotify.client", Locale::En)
            .unwrap();
        assert!(msg.contains("com.spotify.client"));
        assert_eq!(
            app_rule_membership("com.spotify.client", &form.draft),
            AppRuleMembership::MeetingCustom
        );
        assert!(
            form.draft
                .disabled_builtin_blacklist
                .contains(&"com.spotify.client".to_owned())
        );

        // Clicking "+ Exclude" on Spotify removes it from whitelist and re-enables built-in exclusion.
        let _ = form
            .pick_add_to_exclusion_blacklist("com.spotify.client", Locale::En)
            .unwrap();
        assert_eq!(
            app_rule_membership("com.spotify.client", &form.draft),
            AppRuleMembership::ExcludedBuiltIn
        );
        assert!(!form.draft.meeting_whitelist.contains(&"com.spotify.client".to_owned()));

        // Search filters & UTF-8 safe truncation
        let active = vec![
            ActiveAudioAppSnapshot {
                app_name: "京ME 会议".to_owned(),
                identifier: "com.jd.me".to_owned(),
                match_identifiers: vec!["com.jd.me".to_owned()],
                is_output_active: true,
                is_input_active: true,
                classification: AudioAppClassification::MeetingBuiltIn,
            },
            ActiveAudioAppSnapshot {
                app_name: "Spotify".to_owned(),
                identifier: "com.spotify.client".to_owned(),
                match_identifiers: vec!["com.spotify.client".to_owned()],
                is_output_active: true,
                is_input_active: false,
                classification: AudioAppClassification::ExcludedBuiltIn,
            },
        ];
        assert_eq!(filter_active_audio_apps(&active, "jd.me").len(), 1);
        assert_eq!(filter_active_audio_apps(&active, "京me").len(), 1);
        assert!(
            filter_builtin_meeting_apps("discord", Locale::En)
                .iter()
                .any(|s| s.key == "discord")
        );
        assert!(
            filter_builtin_meeting_apps("welink", Locale::En)
                .iter()
                .any(|s| s.key == "welink")
        );
        assert!(
            filter_builtin_meeting_apps("京me", Locale::ZhCn)
                .iter()
                .any(|s| s.key == "jd_me")
        );
        assert!(
            filter_builtin_meeting_apps("浏览器", Locale::ZhCn)
                .iter()
                .any(|s| s.key == "browser"),
            "localized Chinese display names must be searchable"
        );
        assert!(
            filter_builtin_meeting_apps("飞书", Locale::ZhCn)
                .iter()
                .any(|s| s.key == "feishu")
        );
        assert!(
            filter_builtin_blacklist_entries("spotify")
                .iter()
                .any(|e| e.identifier == "com.spotify.client")
        );

        let installed = vec![
            InstalledApp {
                display_name: "Discord".to_owned(),
                identifier: "com.hnc.discord".to_owned(),
                source: crate::platform::InstalledAppSource::MacosApplications,
            },
            InstalledApp {
                display_name: "WeLink".to_owned(),
                identifier: "com.huawei.welink".to_owned(),
                source: crate::platform::InstalledAppSource::MacosApplications,
            },
        ];
        assert_eq!(filter_installed_apps(&installed, "welink", 10).len(), 1);
        assert_eq!(filter_installed_apps(&installed, "", 1).len(), 1);
        assert_eq!(truncate_display_text("京ME超长会议名称测试", 5), "京ME超…");
    }

    #[test]
    fn prefix_exclusion_classification_and_conflict_note_match_recorder_precedence() {
        let mut form = SettingsFormState::from_load_result(Ok(RecorderConfig {
            custom_blacklist: vec!["com.example.suite".to_owned()],
            ..RecorderConfig::default()
        }));

        // Child bundle ID inherits parent exclusion, matching recorder prefix precedence.
        assert_eq!(
            app_rule_membership("com.example.suite.meet", &form.draft),
            AppRuleMembership::ExcludedCustom
        );

        // Clicking "+ Meeting" on child ID must NOT silently delete parent rule or claim it will record.
        let err = form
            .pick_add_to_meeting_whitelist("com.example.suite.meet", Locale::En)
            .unwrap_err();
        assert!(
            err.contains("com.example.suite"),
            "conflict message must name blocking parent exclusion rule: {err}"
        );
        assert!(form.draft.custom_blacklist.contains(&"com.example.suite".to_owned()));
        assert!(!form.draft.meeting_whitelist.contains(&"com.example.suite.meet".to_owned()));
        assert_eq!(
            app_rule_membership("com.example.suite.meet", &form.draft),
            AppRuleMembership::ExcludedCustom
        );

        // Once the parent rule is removed, child can be added cleanly.
        assert!(form.remove_blacklist_entry("com.example.suite"));
        let msg = form
            .pick_add_to_meeting_whitelist("com.example.suite.meet", Locale::En)
            .unwrap();
        assert!(msg.contains("com.example.suite.meet"));
        assert_eq!(
            app_rule_membership("com.example.suite.meet", &form.draft),
            AppRuleMembership::MeetingCustom
        );
        assert_eq!(
            app_rule_membership("com.example.suite.meet.helper", &form.draft),
            AppRuleMembership::MeetingCustom
        );

        // Reactive active audio row title transitions (OUT -> OUT · MIC -> MIC -> ACTIVE).
        let mut app = ActiveAudioAppSnapshot {
            app_name: "Discord".to_owned(),
            identifier: "com.hnc.discord".to_owned(),
            match_identifiers: vec!["com.hnc.discord".to_owned()],
            is_output_active: true,
            is_input_active: false,
            classification: AudioAppClassification::MeetingBuiltIn,
        };
        assert_eq!(format_active_audio_row_title(&app, Locale::En), "Discord  [playing]");
        assert_eq!(format_active_audio_row_title(&app, Locale::ZhCn), "Discord  [播放]");
        app.is_input_active = true;
        assert_eq!(format_active_audio_row_title(&app, Locale::En), "Discord  [playing · mic]");
        assert_eq!(format_active_audio_row_title(&app, Locale::ZhCn), "Discord  [播放 · 用麦]");
        app.is_output_active = false;
        assert_eq!(format_active_audio_row_title(&app, Locale::En), "Discord  [mic]");
        assert_eq!(format_active_audio_row_title(&app, Locale::ZhCn), "Discord  [用麦]");
        app.is_input_active = false;
        assert_eq!(format_active_audio_row_title(&app, Locale::En), "Discord  [active]");
        assert_eq!(format_active_audio_row_title(&app, Locale::ZhCn), "Discord  [使用中]");
    }

    #[test]
    fn msix_candidate_classification_and_atomic_conflict_validation_never_partially_mutate() {
        // 1. MSIX app carrying exe ("meet.exe") + package family name ("com.example.suite.meet_123456789abcd")
        //    under parent custom exclusion "com.example.suite".
        let mut form = SettingsFormState::from_load_result(Ok(RecorderConfig {
            custom_blacklist: vec![
                "com.example.suite".to_owned(),
                "meet.exe".to_owned(),
            ],
            ..RecorderConfig::default()
        }));
        assert!(!form.is_dirty());

        let msix_app = ActiveAudioAppSnapshot {
            app_name: "Suite Meet".to_owned(),
            identifier: "meet.exe".to_owned(),
            match_identifiers: vec![
                "meet.exe".to_owned(),
                "com.example.suite.meet_123456789abcd".to_owned(),
            ],
            is_output_active: true,
            is_input_active: true,
            classification: AudioAppClassification::ExcludedCustom,
        };
        assert_eq!(
            active_audio_app_rule_membership(&msix_app, &form.draft),
            AppRuleMembership::ExcludedCustom
        );

        let draft_before = form.draft.clone();
        let err = form
            .pick_add_to_meeting_whitelist_with_candidates(
                &msix_app.identifier,
                &msix_app.match_identifiers,
                Locale::En,
            )
            .unwrap_err();
        assert!(
            err.contains("com.example.suite"),
            "error must name blocking parent exclusion rule: {err}"
        );
        // Atomic: exact child "meet.exe" MUST NOT have been removed when parent rule still blocks!
        assert_eq!(form.draft, draft_before);
        assert!(
            !form.is_dirty(),
            "failed + Meeting conflict must leave is_dirty() == false"
        );

        // 2. Same atomicity check when both parent and exact child bundle ID are in custom_blacklist.
        let mut child_form = SettingsFormState::from_load_result(Ok(RecorderConfig {
            custom_blacklist: vec![
                "com.example.suite".to_owned(),
                "com.example.suite.meet".to_owned(),
            ],
            ..RecorderConfig::default()
        }));
        let child_before = child_form.draft.clone();
        let err2 = child_form
            .pick_add_to_meeting_whitelist("com.example.suite.meet", Locale::En)
            .unwrap_err();
        assert!(err2.contains("com.example.suite"));
        assert_eq!(child_form.draft, child_before);
        assert!(!child_form.is_dirty());
    }

    #[test]
    fn bilingual_tray_presentation_alerts_badges_and_connection_test_render_zh_cn() {
        let mut status = sample_status();
        let idle_default_zh = TrayPresentation::from_status_for_os(&status, false, None, Locale::ZhCn);
        assert_eq!(idle_default_zh.status_menu_label, "状态：空闲");

        status.auto_detect = false;
        let idle_zh = TrayPresentation::from_status_for_os(&status, false, None, Locale::ZhCn);
        assert_eq!(idle_zh.status_menu_label, "状态：空闲 · 自动录音已关闭");
        assert_eq!(idle_zh.outbox_menu_label, "上传队列：0 等待 · 0 失败");
        assert_eq!(idle_zh.badge_text, "空闲");

        status.state = "standby_preroll".to_owned();
        let standby_zh = TrayPresentation::from_status_for_os(&status, false, None, Locale::ZhCn);
        assert!(standby_zh.title_runs.is_empty());
        assert_eq!(standby_zh.status_menu_label, "状态：待命 · 开会时会自动录音");
        assert_eq!(standby_zh.badge_text, "待命中");

        status.state = "recording".to_owned();
        status.active_meeting_app = Some("zoom".to_owned());
        status.recording_duration_sec = 75.0;
        status.outbox_pending = 2;
        status.outbox_failed = 1;
        status.background_sealing_count = 1;
        status.alerts.push(PlatformAlert {
            kind: PlatformAlertKind::WindowsExtremeLoopbackConflict,
            title: "Windows Audio Loopback Conflict".to_owned(),
            message: "raw guidance".to_owned(),
            silent_secs: Some(6),
        });
        let rec_zh = TrayPresentation::from_status_for_os(
            &status,
            false,
            Some("mic busy"),
            Locale::ZhCn,
        );
        assert_eq!(
            rec_zh.title_runs,
            vec![
                ("⚠ ".to_owned(), Some(TRAY_AMBER_HEX)),
                ("● ".to_owned(), Some(TRAY_RED_HEX)),
                ("录音 01:15".to_owned(), None),
            ]
        );
        assert_eq!(rec_zh.status_menu_label, "状态：● 录音中 01:15 · Zoom");
        assert_eq!(
            rec_zh.outbox_menu_label,
            "上传队列：2 等待 · 1 失败（1 整理中）"
        );
        assert_eq!(
            rec_zh.alert_menu_label.as_deref(),
            Some("⚠ Windows 录不到对方的声音")
        );
        assert_eq!(
            rec_zh.error_menu_label.as_deref(),
            Some("⚠ 最近错误：mic busy")
        );
        assert!(rec_zh.tooltip.contains("警告：Windows 录不到对方的声音"));
        assert_eq!(rec_zh.badge_text, "⚠ ● 录音中 01:15 · Zoom");

        // Alert localization preserves raw diagnostic message on CaptureWarning.
        let cap_alert = PlatformAlert {
            kind: PlatformAlertKind::CaptureWarning,
            title: "Recording Start Failed".to_owned(),
            message: "CoreAudio error -10851".to_owned(),
            silent_secs: None,
        };
        let (cap_title, cap_msg) = localized_alert_display(&cap_alert, Locale::ZhCn);
        assert_eq!(cap_title, "开始录音失败");
        assert_eq!(cap_msg, "CoreAudio error -10851");

        // Badge labels & token status labels in zh-CN.
        assert_eq!(
            AppRuleMembership::MeetingBuiltIn.badge_label(Locale::ZhCn),
            "会议应用（内置）"
        );
        assert_eq!(
            AppRuleMembership::ExcludedCustom.badge_label(Locale::ZhCn),
            "已排除（你添加的）"
        );
        assert_eq!(AppRuleMembership::None.badge_label(Locale::ZhCn), "未设置");

        let draft = SettingsDraft::from_config(&RecorderConfig::default());
        assert_eq!(draft.token_status_label(false, Locale::ZhCn), "访问 Token（未填写）");
        assert_eq!(
            draft.token_status_label(true, Locale::ZhCn),
            "访问 Token（已由命令行指定）"
        );

        // Connection test display in zh-CN preserves raw network error detail.
        let auth_zh = ConnectionTestDisplay::from_report(
            &ServerConnectionReport {
                normalized_url: Some("https://heard.example.com".to_owned()),
                status: ConnectionCheckStatus::AuthFailed { status: 401 },
                capabilities: None,
            },
            Locale::ZhCn,
        );
        assert_eq!(auth_zh.message, "服务端不接受这个 Token（401），请检查访问 Token");
        let unreach_zh = ConnectionTestDisplay::from_report(
            &ServerConnectionReport {
                normalized_url: Some("https://heard.example.com".to_owned()),
                status: ConnectionCheckStatus::Unreachable {
                    detail: "connection refused".to_owned(),
                },
                capabilities: None,
            },
            Locale::ZhCn,
        );
        assert_eq!(unreach_zh.message, "无法连接：connection refused");

        // Manual recording active_meeting_app ("manual") displays localized Chinese label.
        status.active_meeting_app = Some("manual".to_owned());
        status.alerts.clear();
        let manual_zh = TrayPresentation::from_status_for_os(&status, false, None, Locale::ZhCn);
        assert_eq!(manual_zh.status_menu_label, "状态：● 录音中 01:15 · 手动");
        assert_eq!(manual_zh.badge_text, "● 录音中 01:15 · 手动");
    }

    #[test]
    fn zh_cn_validation_errors_localize_out_of_range_numbers_and_token_reuse() {
        let persisted = RecorderConfig {
            server_url: Some("https://old.example.com".to_owned()),
            auth_token: Some("old-secret".to_owned()),
            ..RecorderConfig::default()
        };
        let baseline = SettingsBaseline::from_config(&persisted);

        let mut bad_preroll = SettingsDraft::from_config(&persisted);
        bad_preroll.preroll_secs = "90".to_owned();
        let err = bad_preroll.build_save_delta(&baseline, Locale::ZhCn).unwrap_err();
        assert!(err.contains("会议开始前预录"), "expected zh-CN preroll error, got: {err}");

        let mut bad_chunk = SettingsDraft::from_config(&persisted);
        bad_chunk.chunk_secs = "0".to_owned();
        let err = bad_chunk.build_save_delta(&baseline, Locale::ZhCn).unwrap_err();
        assert!(err.contains("防断电分段"), "expected zh-CN chunk error, got: {err}");

        let mut bad_grace = SettingsDraft::from_config(&persisted);
        bad_grace.end_grace_secs = "-5".to_owned();
        let err = bad_grace.build_save_delta(&baseline, Locale::ZhCn).unwrap_err();
        assert!(err.contains("会议结束后再录"), "expected zh-CN end grace error, got: {err}");

        let mut bad_hold = SettingsDraft::from_config(&persisted);
        bad_hold.whitelist_trigger_hold_secs = "99".to_owned();
        let err = bad_hold.build_save_delta(&baseline, Locale::ZhCn).unwrap_err();
        assert!(err.contains("自定义会议应用持续多久才开始录"), "expected zh-CN hold error, got: {err}");

        let mut reuse_tok = SettingsDraft::from_config(&persisted);
        reuse_tok.server_url = "https://new.example.com".to_owned();
        let err = reuse_tok.build_save_delta(&baseline, Locale::ZhCn).unwrap_err();
        assert!(
            err.contains("清除 Token") && !err.contains("--auth-token"),
            "expected GUI zh-CN token reuse error without CLI flags, got: {err}"
        );
    }

    #[test]
    fn localized_alert_display_covers_all_platform_alert_kinds_and_titles() {
        let tap_alert = PlatformAlert {
            kind: PlatformAlertKind::MacosTapAllZeroWarning,
            title: "System Audio Capture Silent".to_owned(),
            message: "raw tap msg".to_owned(),
            silent_secs: None,
        };
        let (tap_title, tap_msg) = localized_alert_display(&tap_alert, Locale::ZhCn);
        assert_eq!(tap_title, "录不到对方的声音");
        assert!(tap_msg.contains("录屏与系统录音"));

        let win_alert = PlatformAlert {
            kind: PlatformAlertKind::WindowsExtremeLoopbackConflict,
            title: "Windows Audio Loopback Conflict".to_owned(),
            message: "raw win msg".to_owned(),
            silent_secs: Some(6),
        };
        let (win_title, win_msg) = localized_alert_display(&win_alert, Locale::ZhCn);
        assert_eq!(win_title, "Windows 录不到对方的声音");
        assert!(win_msg.contains("有线 / USB 耳机"));

        for (raw_title, expected_zh) in [
            ("Recording Start Failed", "开始录音失败"),
            ("Capture Start Failed", "启动音频采集失败"),
            ("Standby Pre-Roll Unavailable", "会议前预录暂不可用"),
            ("Auto-Record Promotion Failed", "自动开始录音失败"),
            ("Auto-Record Failed", "自动录音失败"),
            ("Custom Unknown Alert", "Custom Unknown Alert"),
        ] {
            let alert = PlatformAlert {
                kind: PlatformAlertKind::CaptureWarning,
                title: raw_title.to_owned(),
                message: "raw driver err".to_owned(),
                silent_secs: None,
            };
            let (title, msg) = localized_alert_display(&alert, Locale::ZhCn);
            assert_eq!(title, expected_zh);
            assert_eq!(msg, "raw driver err");
        }
    }

    #[test]
    fn field_errors_report_each_bad_field_and_clear_once_fixed() {
        let persisted = RecorderConfig::default();
        let baseline = SettingsBaseline::from_config(&persisted);
        let mut draft = SettingsDraft::from_config(&persisted);
        assert_eq!(draft.field_errors(Locale::En).count(), 0);

        draft.preroll_secs = "abc".to_owned();
        draft.chunk_secs = "0".to_owned();
        let errors = draft.field_errors(Locale::ZhCn);
        assert_eq!(errors.count(), 2);
        assert_eq!(errors.preroll_secs.as_deref(), Some("请输入 0 到 60 之间的整数"));
        assert_eq!(errors.chunk_secs.as_deref(), Some("请输入大于 0 的整数"));
        assert_eq!(
            draft.build_save_delta(&baseline, Locale::ZhCn).unwrap_err(),
            "有 2 项填写有误，请看标红的输入框"
        );

        draft.preroll_secs = "10".to_owned();
        draft.chunk_secs = "99999999999".to_owned();
        let errors = draft.field_errors(Locale::En);
        assert_eq!(errors.preroll_secs, None, "a fixed field clears its own error");
        assert_eq!(
            errors.chunk_secs,
            Some(format!("Must be {MAX_CHUNK_SECS} seconds or less"))
        );
        assert_eq!(
            draft.build_save_delta(&baseline, Locale::En).unwrap_err(),
            format!("Crash-safe segment length (s): Must be {MAX_CHUNK_SECS} seconds or less")
        );
    }

    #[test]
    fn excluding_a_meeting_app_is_reported_as_blocked_with_a_warning() {
        let mut form = SettingsFormState::from_load_result(Ok(RecorderConfig::default()));
        assert!(blocked_meeting_app_names(&form.draft, Locale::ZhCn).is_empty());

        let msg = form
            .pick_add_to_exclusion_blacklist("com.electron.lark", Locale::ZhCn)
            .unwrap();
        let (warn, feedback) = exclusion_added_feedback("com.electron.lark", msg, Locale::ZhCn);
        assert!(warn);
        assert!(feedback.contains("飞书"), "{feedback}");
        assert_eq!(blocked_meeting_app_names(&form.draft, Locale::ZhCn), vec!["飞书"]);
        assert_eq!(
            blocked_meeting_app_names(&form.draft, Locale::En),
            vec!["Feishu / Lark"]
        );

        let msg = form
            .pick_add_to_exclusion_blacklist("com.google.chrome", Locale::ZhCn)
            .unwrap();
        let (warn, feedback) = exclusion_added_feedback("com.google.chrome", msg, Locale::ZhCn);
        assert!(warn);
        assert!(feedback.contains("com.google.chrome"), "{feedback}");
        assert_eq!(
            blocked_meeting_app_names(&form.draft, Locale::ZhCn),
            vec!["飞书", "网页会议（浏览器） (com.google.chrome)"]
        );

        let msg = form
            .pick_add_to_exclusion_blacklist("com.spotify.client", Locale::En)
            .unwrap();
        let (warn, _) = exclusion_added_feedback("com.spotify.client", msg, Locale::En);
        assert!(!warn, "excluding a media app is not a conflict");

        form.edit_use_builtin_meeting_apps(false);
        assert!(
            blocked_meeting_app_names(&form.draft, Locale::En).is_empty(),
            "a turned-off built-in list cannot be blocked"
        );
    }

    #[test]
    fn active_audio_picker_hides_background_system_daemons() {
        let app = |name: &str, id: &str, classification: AudioAppClassification| {
            ActiveAudioAppSnapshot {
                app_name: name.to_owned(),
                identifier: id.to_owned(),
                match_identifiers: Vec::new(),
                is_output_active: true,
                is_input_active: false,
                classification,
            }
        };
        let apps = vec![
            app("corespeechd", "com.apple.corespeech", AudioAppClassification::Normal),
            app("systemsoundserverd", "systemsoundserverd", AudioAppClassification::Normal),
            app("obs", "obs", AudioAppClassification::Normal),
            app("discord", "discord", AudioAppClassification::MeetingBuiltIn),
            app("zoom.us", "us.zoom.xos", AudioAppClassification::MeetingBuiltIn),
            app("FaceTime", "com.apple.FaceTime", AudioAppClassification::MeetingBuiltIn),
            app("Heard", "app.heard.desktop", AudioAppClassification::Normal),
            app("Lark", "com.electron.lark", AudioAppClassification::MeetingBuiltIn),
        ];
        let names: Vec<String> = filter_active_audio_apps(&apps, "")
            .into_iter()
            .map(|a| a.app_name)
            .collect();
        assert_eq!(names, vec!["obs", "discord", "zoom.us", "FaceTime", "Lark"]);
    }

    #[test]
    fn count_matching_installed_apps_tracks_search_truncation() {
        let apps: Vec<InstalledApp> = (0..12)
            .map(|i| InstalledApp {
                display_name: format!("Meeting Tool {i}"),
                identifier: format!("com.example.tool{i}"),
                source: crate::platform::InstalledAppSource::MacosApplications,
            })
            .collect();
        assert_eq!(count_matching_installed_apps(&apps, ""), 12);
        assert_eq!(count_matching_installed_apps(&apps, "tool"), 12);
        assert_eq!(filter_installed_apps(&apps, "tool", 8).len(), 8);
        assert_eq!(count_matching_installed_apps(&apps, "tool1"), 3);
    }

    #[test]
    fn runtime_errors_are_translated_and_unknown_ones_kept() {
        let zh = Locale::ZhCn.fmt_start_failed("timed out waiting for recorder runtime start");
        assert!(zh.contains("系统授权窗口"), "{zh}");
        assert!(!zh.contains("timed out"));
        assert_eq!(
            Locale::ZhCn.localize_runtime_error(
                "server_url is not configured; configure a server before flushing outbox"
            ),
            "还没有填写服务端地址，请在「设置 → 连接服务端」里填写。"
        );
        assert_eq!(
            Locale::En.localize_runtime_error("CoreAudio error -10851"),
            "CoreAudio error -10851"
        );
    }

    #[test]
    fn tray_setup_state_and_render_key_require_both_server_url_and_auth_token() {
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("https://heard.example.com".to_owned());
        status.auth_token_configured = false;

        let url_only = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(
            url_only.needs_server_setup,
            "tray must still prompt for server setup when server_url is set without auth_token"
        );
        let key_url_only = TrayRenderKey::from_state(&status, false, None, false, Locale::En);

        status.auth_token_configured = true;
        let ready = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(
            !ready.needs_server_setup,
            "tray setup prompt must clear once both server_url and auth_token are configured"
        );
        let key_ready = TrayRenderKey::from_state(&status, false, None, false, Locale::En);
        assert_ne!(
            key_url_only, key_ready,
            "TrayRenderKey must change when auth_token_configured flips so macOS tray rebuilds"
        );

        status.auth_token_configured = false;
        let after_cli_clear =
            TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(
            after_cli_clear.needs_server_setup,
            "clearing auth_token externally must re-enable tray setup prompt"
        );
        let key_after_clear = TrayRenderKey::from_state(&status, false, None, false, Locale::En);
        assert_ne!(key_ready, key_after_clear);
    }

    #[test]
    fn onboarding_checklist_tracks_runtime_auth_token_and_macos_tcc_updates() {
        use heard_recorder::runtime::MacosTccReadiness;

        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("https://heard.example.com".to_owned());
        status.auth_token_configured = false;
        status.auto_detect = true;
        status.macos_tcc = Some(MacosTccReadiness {
            microphone_status: "Not Determined".to_owned(),
            microphone_authorized: false,
            tap_api_supported: true,
            tap_bundle_id_filter_supported: false,
            system_audio_permission_note: String::new(),
            bundle_id: "app.heard.desktop".to_owned(),
            signing_status: "signed".to_owned(),
            usage_descriptions_present: true,
            audio_process_count: 0,
        });

        let step0 = OnboardingChecklistState::from_status(&status);
        let tray0 = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(!step0.server_done);
        assert!(tray0.needs_server_setup);
        assert!(!step0.mic_done);
        assert!(!step0.mic_denied);
        assert!(!step0.is_complete());

        status.auth_token_configured = true;
        let step1 = OnboardingChecklistState::from_status(&status);
        let tray1 = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(step1.server_done);
        assert!(!tray1.needs_server_setup);
        assert!(!step1.mic_done);
        assert!(!step1.is_complete());

        if let Some(ref mut tcc) = status.macos_tcc {
            tcc.microphone_status = "Denied".to_owned();
            tcc.microphone_authorized = false;
        }
        let step_denied = OnboardingChecklistState::from_status(&status);
        assert!(!step_denied.mic_done);
        assert!(step_denied.mic_denied);
        assert!(!step_denied.is_complete());

        if let Some(ref mut tcc) = status.macos_tcc {
            tcc.microphone_status = "Authorized".to_owned();
            tcc.microphone_authorized = true;
        }
        let step_done = OnboardingChecklistState::from_status(&status);
        assert!(step_done.server_done);
        assert!(step_done.mic_done);
        assert!(!step_done.mic_denied);
        assert!(step_done.auto_done);
        assert!(step_done.is_complete());

        status.auth_token_configured = false;
        let step_after_cli_clear = OnboardingChecklistState::from_status(&status);
        let tray_after_cli_clear =
            TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(!step_after_cli_clear.server_done);
        assert!(tray_after_cli_clear.needs_server_setup);
        assert!(!step_after_cli_clear.is_complete());
    }

    #[test]
    fn delete_x_then_restore_x_and_add_y_during_in_flight_save_never_loses_x() {
        let initial = RecorderConfig {
            custom_blacklist: vec!["com.example.x".to_owned()],
            ..RecorderConfig::default()
        };
        let mut form = SettingsFormState::from_load_result(Ok(initial.clone()));

        assert!(form.remove_blacklist_entry("com.example.x"));
        let SaveRequest::Dispatch {
            seq: seq1,
            delta: delta1,
        } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected immediate dispatch for first save");
        };
        assert!(form.is_save_in_flight());
        assert!(!form.can_save());
        assert_eq!(delta1.blacklist.removed_apps, vec!["com.example.x"]);

        form.edit_blacklist_input("com.example.x".to_owned());
        form.add_blacklist_entry(Locale::En).unwrap();
        form.edit_blacklist_input("com.example.y".to_owned());
        form.add_blacklist_entry(Locale::En).unwrap();
        assert!(form.can_save());

        assert_eq!(form.request_save(Locale::En).unwrap(), SaveRequest::Queued);
        assert!(form.has_queued_save());
        assert!(!form.can_save());

        let mut disk = initial;
        disk.apply_blacklist_delta(&delta1.blacklist).unwrap();
        assert!(disk.custom_blacklist.is_empty());

        let SaveDoneOutcome::DispatchNext {
            seq: seq2,
            delta: delta2,
            locale: next_locale,
        } = form.apply_save_done(seq1, Ok(disk.clone()))
        else {
            panic!("expected queued save to dispatch immediately after save 1");
        };
        assert_eq!(next_locale, Locale::En);
        assert_eq!(
            delta2.blacklist.added_apps,
            vec!["com.example.x".to_owned(), "com.example.y".to_owned()]
        );
        assert!(delta2.blacklist.removed_apps.is_empty());

        disk.apply_blacklist_delta(&delta2.blacklist).unwrap();
        assert_eq!(
            form.apply_save_done(seq2, Ok(disk.clone())),
            SaveDoneOutcome::Idle
        );
        assert!(!form.is_save_in_flight());
        assert!(!form.is_dirty());
        assert_eq!(
            disk.custom_blacklist,
            vec!["com.example.x".to_owned(), "com.example.y".to_owned()],
            "restored entry X must survive when saved after an in-flight deletion"
        );
    }

    #[test]
    fn delete_x_then_restore_only_x_during_in_flight_save_queues_restore_even_when_draft_matches_old_baseline() {
        let initial = RecorderConfig {
            custom_blacklist: vec!["com.example.x".to_owned()],
            ..RecorderConfig::default()
        };
        let mut form = SettingsFormState::from_load_result(Ok(initial.clone()));

        assert!(form.remove_blacklist_entry("com.example.x"));
        let SaveRequest::Dispatch {
            seq: seq1,
            delta: delta1,
        } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };

        form.edit_blacklist_input("com.example.x".to_owned());
        form.add_blacklist_entry(Locale::En).unwrap();
        assert_eq!(form.draft.custom_blacklist, form.baseline.custom_blacklist);
        assert!(form.is_dirty());
        assert!(form.can_save());
        assert_eq!(form.request_save(Locale::En).unwrap(), SaveRequest::Queued);

        let mut disk = initial;
        disk.apply_blacklist_delta(&delta1.blacklist).unwrap();
        assert!(disk.custom_blacklist.is_empty());

        let SaveDoneOutcome::DispatchNext {
            seq: seq2,
            delta: delta2,
            ..
        } = form.apply_save_done(seq1, Ok(disk.clone()))
        else {
            panic!("expected restore save to dispatch");
        };
        assert_eq!(delta2.blacklist.added_apps, vec!["com.example.x"]);
        disk.apply_blacklist_delta(&delta2.blacklist).unwrap();
        assert_eq!(
            form.apply_save_done(seq2, Ok(disk.clone())),
            SaveDoneOutcome::Idle
        );
        assert_eq!(disk.custom_blacklist, vec!["com.example.x"]);
    }

    #[test]
    fn save_queue_handles_already_in_flight_failed_save_validation_error_and_reload() {
        let mut form = SettingsFormState::from_load_result(Ok(RecorderConfig::default()));
        assert_eq!(
            form.request_save(Locale::En).unwrap(),
            SaveRequest::NothingToSave
        );

        form.edit_chunk_secs("45".to_owned());
        let SaveRequest::Dispatch { seq: seq1, .. } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };
        assert_eq!(
            form.request_save(Locale::En).unwrap(),
            SaveRequest::AlreadyInFlight
        );

        form.edit_preroll_secs("15".to_owned());
        assert_eq!(form.request_save(Locale::En).unwrap(), SaveRequest::Queued);
        assert!(form.discard_failed_save(seq1));
        assert!(!form.discard_failed_save(seq1));
        assert!(!form.is_save_in_flight());
        assert!(!form.has_queued_save());
        assert_eq!(form.draft.chunk_secs, "45");
        assert_eq!(form.draft.preroll_secs, "15");

        let SaveRequest::Dispatch { seq: seq2, .. } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };
        form.edit_server_url("ftp://invalid.example".to_owned());
        assert_eq!(form.request_save(Locale::En).unwrap(), SaveRequest::Queued);
        let disk_after_seq2 = RecorderConfig {
            chunk_secs: 45,
            preroll_secs: 15,
            ..RecorderConfig::default()
        };
        let outcome = form.apply_save_done(seq2, Ok(disk_after_seq2));
        assert!(
            matches!(
                outcome,
                SaveDoneOutcome::QueuedValidationFailed {
                    has_field_errors: false,
                    ..
                }
            ),
            "unexpected outcome: {outcome:?}"
        );
        assert!(!form.is_save_in_flight());
        assert_eq!(form.baseline.chunk_secs, 45);
        assert_eq!(form.draft.server_url, "ftp://invalid.example");

        form.edit_server_url(String::new());
        form.edit_chunk_secs("50".to_owned());
        let SaveRequest::Dispatch { seq: seq3, .. } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };
        form.edit_preroll_secs("25".to_owned());
        assert_eq!(form.request_save(Locale::En).unwrap(), SaveRequest::Queued);
        form.reload_from_disk(Ok(RecorderConfig {
            chunk_secs: 45,
            preroll_secs: 15,
            ..RecorderConfig::default()
        }));
        assert!(form.is_save_in_flight());
        assert!(!form.has_queued_save());
        assert_eq!(
            form.apply_save_done(
                seq3,
                Ok(RecorderConfig {
                    chunk_secs: 50,
                    preroll_secs: 20,
                    ..RecorderConfig::default()
                })
            ),
            SaveDoneOutcome::Idle
        );
        assert!(!form.is_save_in_flight());
        assert_eq!(form.draft.chunk_secs, "50");
        assert_eq!(form.draft.preroll_secs, "20");
    }

    #[test]
    fn queued_clear_token_survives_window_close_and_post_queue_edits_stay_uncommitted() {
        let initial = RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: Some("secret-v1".to_owned()),
            chunk_secs: 60,
            preroll_secs: 10,
            ..RecorderConfig::default()
        };
        let mut form = SettingsFormState::from_load_result(Ok(initial.clone()));

        form.edit_chunk_secs("45".to_owned());
        let SaveRequest::Dispatch {
            seq: seq1,
            delta: delta1,
        } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };
        assert_eq!(delta1.patch.chunk_secs, Some(45));

        form.toggle_clear_auth_token();
        assert_eq!(form.request_save(Locale::En).unwrap(), SaveRequest::Queued);
        assert!(!form.can_save());

        form.clear_ephemeral_token_edits();
        form.edit_preroll_secs("18".to_owned());
        form.edit_blacklist_input("com.post.queue".to_owned());
        form.add_blacklist_entry(Locale::En).unwrap();
        assert!(form.can_save());

        let mut disk = initial;
        disk.apply_patch(&delta1.patch).unwrap();
        let SaveDoneOutcome::DispatchNext {
            seq: seq2,
            delta: delta2,
            ..
        } = form.apply_save_done(seq1, Ok(disk.clone()))
        else {
            panic!("expected frozen queued clear_auth_token to dispatch");
        };
        assert!(delta2.patch.clear_auth_token);
        assert_eq!(delta2.patch.preroll_secs, None);
        assert!(delta2.blacklist.is_empty());

        disk.apply_patch(&delta2.patch).unwrap();
        assert_eq!(disk.auth_token, None);
        assert_eq!(disk.preroll_secs, 10);
        assert!(disk.custom_blacklist.is_empty());

        assert_eq!(
            form.apply_save_done(seq2, Ok(disk)),
            SaveDoneOutcome::Idle
        );
        assert_eq!(form.draft.preroll_secs, "18");
        assert_eq!(form.draft.custom_blacklist, vec!["com.post.queue"]);
        assert!(form.is_dirty());
    }

    #[test]
    fn queued_credential_change_detects_external_cli_credential_update_instead_of_overwriting() {
        use heard_recorder::cli::{
            DaemonCliOverrides, DaemonRuntimeConfig, ResolvedRuntimeArgs,
        };
        use std::sync::atomic::{AtomicU64, Ordering};

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!("hd-qfp-{}-{id}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let initial = RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: Some("tok-A".to_owned()),
            chunk_secs: 60,
            ..RecorderConfig::default()
        };
        initial.save(&dir).unwrap();
        let fp_a = credential_fingerprint(&initial);

        let mut form = SettingsFormState::from_load_result(Ok(initial.clone()));
        form.edit_chunk_secs("75".to_owned());
        let SaveRequest::Dispatch {
            seq: seq1,
            delta: delta1,
        } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };

        form.toggle_clear_auth_token();
        assert_eq!(form.request_save(Locale::En).unwrap(), SaveRequest::Queued);

        let mut disk_after_seq1_and_cli = initial;
        disk_after_seq1_and_cli.apply_patch(&delta1.patch).unwrap();
        disk_after_seq1_and_cli.auth_token = Some("tok-B".to_owned());
        disk_after_seq1_and_cli.save(&dir).unwrap();
        let fp_b = credential_fingerprint(&disk_after_seq1_and_cli);
        assert_ne!(fp_a, fp_b);

        let SaveDoneOutcome::DispatchNext {
            seq: seq2,
            delta: delta2,
            ..
        } = form.apply_save_done(seq1, Ok(disk_after_seq1_and_cli))
        else {
            panic!("expected queued clear_auth_token dispatch");
        };
        assert!(delta2.patch.clear_auth_token);
        assert_eq!(
            delta2.expected_credential_fingerprint.as_deref(),
            Some(fp_a.as_str())
        );

        let resolved =
            ResolvedRuntimeArgs::from_cli(Some(dir.clone()), None, None, false).unwrap();
        let runtime_cfg =
            DaemonRuntimeConfig::from_runtime(&resolved, DaemonCliOverrides::default()).unwrap();
        let conflict = runtime_cfg
            .prepare_settings_delta(&dir, &delta2, &[], false)
            .unwrap_err();
        assert!(
            conflict
                .to_string()
                .contains("server credentials were modified externally"),
            "unexpected error: {conflict:#}"
        );
        assert!(form.discard_failed_save(seq2));
        assert_eq!(
            RecorderConfig::load(&dir).unwrap().auth_token.as_deref(),
            Some("tok-B")
        );

        let mut form2 = SettingsFormState::from_load_result(RecorderConfig::load(&dir));
        form2.edit_server_url("http://127.0.0.1:19002".to_owned());
        form2.edit_auth_token_input("tok-A1".to_owned());
        let SaveRequest::Dispatch {
            seq: s1,
            delta: d1,
        } = form2.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };
        form2.edit_server_url("http://127.0.0.1:19003".to_owned());
        form2.edit_auth_token_input("tok-A2".to_owned());
        assert_eq!(form2.request_save(Locale::En).unwrap(), SaveRequest::Queued);

        let mut disk_a1 = RecorderConfig::load(&dir).unwrap();
        disk_a1.apply_patch(&d1.patch).unwrap();
        disk_a1.save(&dir).unwrap();
        let fp_a1 = credential_fingerprint(&disk_a1);

        let SaveDoneOutcome::DispatchNext { delta: d2, .. } =
            form2.apply_save_done(s1, Ok(disk_a1))
        else {
            panic!("expected dispatch");
        };
        assert_eq!(
            d2.expected_credential_fingerprint.as_deref(),
            Some(fp_a1.as_str())
        );
        let resolved2 =
            ResolvedRuntimeArgs::from_cli(Some(dir.clone()), None, None, false).unwrap();
        let runtime_cfg2 =
            DaemonRuntimeConfig::from_runtime(&resolved2, DaemonCliOverrides::default()).unwrap();
        assert!(
            runtime_cfg2
                .prepare_settings_delta(&dir, &d2, &[], false)
                .is_ok()
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn failed_disk_reload_on_save_receipt_never_drops_queued_delete_as_noop() {
        let mut form = SettingsFormState::from_load_result(Ok(RecorderConfig::default()));
        form.edit_blacklist_input("com.example.x".to_owned());
        form.add_blacklist_entry(Locale::En).unwrap();
        let SaveRequest::Dispatch { seq: seq1, .. } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };

        assert!(form.remove_blacklist_entry("com.example.x"));
        assert_eq!(form.request_save(Locale::En).unwrap(), SaveRequest::Queued);

        let outcome = form.apply_save_done(seq1, Err(anyhow::anyhow!("transient I/O failure")));
        assert!(
            matches!(
                outcome,
                SaveDoneOutcome::ReceiptReloadFailed {
                    had_queued_save: true,
                    ..
                }
            ),
            "failed reload must not treat queued delete as Idle no-op: {outcome:?}"
        );
        assert!(form.baseline.load_error.is_some());
        assert!(!form.is_save_in_flight());
        assert!(form.draft.custom_blacklist.is_empty());
    }

    #[test]
    fn merge_config_apply_warnings_deduplicates_and_formats_followup_and_uploader_errors() {
        use heard_recorder::runtime::{ConfigApplyWarning, ConfigApplyWarningKind};

        let w1 = ConfigApplyWarning {
            kind: ConfigApplyWarningKind::StandbyPreRollStartFailed,
            detail: "microphone permission denied".to_owned(),
        };
        let w2 = ConfigApplyWarning {
            kind: ConfigApplyWarningKind::UploaderReconfigureFailed,
            detail: "background uploader thread is not running".to_owned(),
        };
        let mut carried = Vec::new();
        merge_config_apply_warnings(&mut carried, std::slice::from_ref(&w1));
        merge_config_apply_warnings(&mut carried, &[w1.clone(), w2.clone()]);
        assert_eq!(carried, vec![w1, w2]);

        let next_en = Locale::En.fmt_save_committed_with_warnings_and_next(&carried[..1]);
        assert!(next_en.contains("saving follow-up changes"), "{next_en}");
        assert!(next_en.contains("standby pre-roll could not start"), "{next_en}");

        let err_zh = Locale::ZhCn
            .fmt_prior_save_warned_and_followup_error(&carried[..1], "服务端地址格式无效");
        assert!(err_zh.contains("服务端地址格式无效"), "{err_zh}");
        assert!(err_zh.contains("待命预录暂未启动"), "{err_zh}");

        let reload_en = Locale::En.fmt_save_receipt_reload_failed(
            "permission denied",
            true,
            &carried[..1],
        );
        assert!(reload_en.contains("queued follow-up changes were not applied"), "{reload_en}");
        assert!(reload_en.contains("standby pre-roll could not start"), "{reload_en}");

        let uploader_zh = Locale::ZhCn.localize_runtime_error(
            "background uploader worker is unavailable; restart recorder or retry saving server settings",
        );
        assert!(uploader_zh.contains("后台上传器已停止"), "{uploader_zh}");
        assert!(!uploader_zh.contains("还没有填写服务端地址"), "{uploader_zh}");
    }

    #[test]
    fn committed_save_warning_refreshes_credential_fingerprint_and_formats_bilingual_warnings() {
        use heard_recorder::runtime::{ConfigApplyWarning, ConfigApplyWarningKind};

        let warnings = vec![
            ConfigApplyWarning {
                kind: ConfigApplyWarningKind::StandbyPreRollStartFailed,
                detail: "microphone permission denied".to_owned(),
            },
            ConfigApplyWarning {
                kind: ConfigApplyWarningKind::UploaderReconfigureFailed,
                detail: "background uploader thread is not running".to_owned(),
            },
        ];
        let en = Locale::En.fmt_save_committed_with_warnings(&warnings);
        assert!(en.contains("Settings saved, with a warning:"), "{en}");
        assert!(en.contains("standby pre-roll could not start"), "{en}");
        assert!(en.contains("background uploader could not reload"), "{en}");

        let zh = Locale::ZhCn.fmt_save_committed_with_warnings(&warnings);
        assert!(zh.contains("设置已保存，但有运行期提示："), "{zh}");
        assert!(zh.contains("待命预录暂未启动"), "{zh}");
        assert!(zh.contains("后台上传器重载失败"), "{zh}");

        let auto_zh = Locale::ZhCn.fmt_auto_detect_committed_with_warnings(true, &warnings[..1]);
        assert!(auto_zh.contains("已开启自动录音"), "{auto_zh}");
        assert!(auto_zh.contains("待命预录暂未启动"), "{auto_zh}");

        let initial = RecorderConfig {
            server_url: Some("http://127.0.0.1:19001".to_owned()),
            auth_token: Some("tok-1".to_owned()),
            ..RecorderConfig::default()
        };
        let mut form = SettingsFormState::from_load_result(Ok(initial));
        form.edit_server_url("http://127.0.0.1:19002".to_owned());
        form.edit_auth_token_input("tok-2".to_owned());
        let SaveRequest::Dispatch {
            seq: seq1,
            delta: delta1,
        } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };

        let disk_after_warned_commit = RecorderConfig {
            server_url: Some("http://127.0.0.1:19002".to_owned()),
            auth_token: Some("tok-2".to_owned()),
            ..RecorderConfig::default()
        };
        assert_eq!(
            form.apply_save_done(seq1, Ok(disk_after_warned_commit.clone())),
            SaveDoneOutcome::Idle
        );

        form.edit_server_url("http://127.0.0.1:19003".to_owned());
        form.edit_auth_token_input("tok-3".to_owned());
        let SaveRequest::Dispatch { delta: delta2, .. } = form.request_save(Locale::En).unwrap()
        else {
            panic!("expected dispatch");
        };
        assert_ne!(
            delta1.expected_credential_fingerprint,
            delta2.expected_credential_fingerprint
        );
        assert_eq!(
            delta2.expected_credential_fingerprint.as_deref(),
            Some(
                heard_recorder::cli::credential_fingerprint(&disk_after_warned_commit).as_str()
            )
        );
    }

    #[test]
    fn windows_missing_mic_renders_unavailable_guidance_in_en_and_zh_and_clears_on_recovery() {
        use heard_recorder::runtime::CaptureAvailability;

        // Simulated Windows status with server configured, auto_detect saved as true,
        // macos_tcc = None, and missing microphone alert + CaptureAvailability::NoInputDevice.
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("https://heard.example.com".to_owned());
        status.auth_token_configured = true;
        status.auto_detect = true;
        status.macos_tcc = None;
        status.capture_availability = CaptureAvailability::NoInputDevice;
        status.alerts.push(PlatformAlert {
            kind: PlatformAlertKind::MicrophoneUnavailable,
            title: "No Microphone Detected".to_owned(),
            message: "raw".to_owned(),
            silent_secs: None,
        });

        // 1. Onboarding checklist on Windows MUST reflect missing mic instead of blindly true.
        let checklist = OnboardingChecklistState::from_status(&status);
        assert!(checklist.server_done);
        assert!(checklist.auto_done);
        assert!(!checklist.mic_done, "Windows missing mic must mark mic_done=false");
        assert!(checklist.mic_unavailable);
        assert!(!checklist.is_complete());

        // 2. Settings auto-detect card MUST NOT claim auto-record is active in either EN or ZH.
        let card_en = auto_detect_card_presentation(&status, Locale::En);
        assert!(card_en.is_warning);
        assert!(card_en.show_mic_recovery_actions);
        assert_ne!(card_en.description, Locale::En.t().auto_record_on_desc);
        assert!(
            card_en.description.contains("Preference saved (On)")
                && card_en.description.contains("no active microphone"),
            "EN card desc: {}",
            card_en.description
        );

        let card_zh = auto_detect_card_presentation(&status, Locale::ZhCn);
        assert!(card_zh.is_warning);
        assert!(card_zh.show_mic_recovery_actions);
        assert_ne!(card_zh.description, Locale::ZhCn.t().auto_record_on_desc);
        assert!(
            card_zh.description.contains("已保留开启偏好")
                && card_zh.description.contains("未检测到可用麦克风"),
            "ZH card desc: {}",
            card_zh.description
        );

        // 3. Alert display & tray presentation in EN and ZH.
        let (alert_title_en, alert_msg_en) = localized_alert_display(&status.alerts[0], Locale::En);
        assert_eq!(alert_title_en, "No Microphone Detected");
        assert!(alert_msg_en.contains("Connect a microphone"));

        let (alert_title_zh, alert_msg_zh) =
            localized_alert_display(&status.alerts[0], Locale::ZhCn);
        assert_eq!(alert_title_zh, "未检测到可用麦克风");
        assert!(alert_msg_zh.contains("连接麦克风") && alert_msg_zh.contains("默认输入设备"));

        let tray_en = TrayPresentation::from_status_for_os(&status, true, None, Locale::En);
        assert!(tray_en.capture_unavailable);
        assert_eq!(tray_en.badge_tone, StatusTone::Warning);
        assert_eq!(tray_en.badge_text, "⚠ No Microphone");
        assert!(tray_en.status_menu_label.contains("Recording unavailable"));
        assert_eq!(
            tray_en.alert_menu_label.as_deref(),
            Some("⚠ No Microphone Detected")
        );

        let tray_zh = TrayPresentation::from_status_for_os(&status, true, None, Locale::ZhCn);
        assert!(tray_zh.capture_unavailable);
        assert_eq!(tray_zh.badge_tone, StatusTone::Warning);
        assert_eq!(tray_zh.badge_text, "⚠ 缺少麦克风");
        assert!(tray_zh.status_menu_label.contains("无法录音"));
        assert_eq!(
            tray_zh.alert_menu_label.as_deref(),
            Some("⚠ 未检测到可用麦克风")
        );

        // 4. Raw 0x80070490 runtime error localizes cleanly in both EN and ZH.
        let raw_hresult = "failed to start Windows raw WASAPI microphone capture: failed to open default Windows audio endpoint: Windows returned an error: 找不到元素。 (0x80070490)";
        let localized_en = Locale::En.fmt_start_failed(raw_hresult);
        assert!(
            !localized_en.contains("0x80070490") && localized_en.contains("Connect a microphone"),
            "EN localized start error: {localized_en}"
        );
        let localized_zh = Locale::ZhCn.fmt_start_failed(raw_hresult);
        assert!(
            !localized_zh.contains("0x80070490") && localized_zh.contains("连接麦克风"),
            "ZH localized start error: {localized_zh}"
        );

        // 5. Key changes and UI recovers immediately upon receiving a healthy snapshot.
        let key_unavail = TrayRenderKey::from_state(&status, false, None, false, Locale::En);
        status.capture_availability = CaptureAvailability::Ready;
        status.alerts.clear();
        status.state = "standby_preroll".to_owned();

        let key_ready = TrayRenderKey::from_state(&status, false, None, false, Locale::En);
        assert_ne!(key_unavail, key_ready);

        let recovered_checklist = OnboardingChecklistState::from_status(&status);
        assert!(recovered_checklist.mic_done);
        assert!(!recovered_checklist.mic_unavailable);
        assert!(recovered_checklist.is_complete());

        let recovered_card_en = auto_detect_card_presentation(&status, Locale::En);
        assert!(!recovered_card_en.is_warning);
        assert!(!recovered_card_en.show_mic_recovery_actions);
        assert_eq!(
            recovered_card_en.description,
            Locale::En.t().auto_record_on_desc
        );

        let recovered_tray_zh =
            TrayPresentation::from_status_for_os(&status, true, None, Locale::ZhCn);
        assert!(!recovered_tray_zh.capture_unavailable);
        assert_eq!(recovered_tray_zh.badge_tone, StatusTone::Standby);
        assert_eq!(recovered_tray_zh.alert_menu_label, None);

        // 6. Standby unplug prioritizes NoInputDevice over standby in TrayPresentation, and
        // mid-recording mic drop surfaces local-mic-interrupted warning in the card.
        status.state = "standby_preroll".to_owned();
        status.capture_availability = CaptureAvailability::NoInputDevice;
        let standby_unplug_en =
            TrayPresentation::from_status_for_os(&status, true, None, Locale::En);
        assert!(standby_unplug_en.capture_unavailable);
        assert_eq!(standby_unplug_en.badge_tone, StatusTone::Warning);
        assert!(
            standby_unplug_en
                .status_menu_label
                .contains("Recording unavailable"),
            "NoInputDevice must override standby label: {}",
            standby_unplug_en.status_menu_label
        );

        status.state = "recording".to_owned();
        let rec_drop_en = auto_detect_card_presentation(&status, Locale::En);
        assert!(rec_drop_en.is_warning);
        assert!(rec_drop_en.show_mic_recovery_actions);
        assert!(
            rec_drop_en.description.contains("Microphone disconnected"),
            "expected mid-recording disconnect warning: {}",
            rec_drop_en.description
        );
        let rec_drop_zh = auto_detect_card_presentation(&status, Locale::ZhCn);
        assert!(rec_drop_zh.is_warning);
        assert!(rec_drop_zh.description.contains("麦克风已断开"));
        let rec_tray_en = TrayPresentation::from_status_for_os(&status, true, None, Locale::En);
        assert!(rec_tray_en.capture_unavailable);
        assert_eq!(rec_tray_en.badge_tone, StatusTone::Warning);
        assert_eq!(
            rec_tray_en.alert_menu_label.as_deref(),
            Some("⚠ Microphone Disconnected")
        );

        let rec_mic_alert = PlatformAlert {
            kind: PlatformAlertKind::MicrophoneUnavailable,
            title: "No Microphone Detected".to_owned(),
            message: "raw".to_owned(),
            silent_secs: None,
        };
        let (rec_alert_title_en, rec_alert_msg_en) =
            localized_alert_display_for_status(&rec_mic_alert, &status, Locale::En);
        assert_eq!(rec_alert_title_en, "Microphone Disconnected");
        assert_eq!(
            rec_alert_msg_en,
            Locale::En.t().auto_record_recording_mic_interrupted_desc
        );
        let (rec_alert_title_zh, rec_alert_msg_zh) =
            localized_alert_display_for_status(&rec_mic_alert, &status, Locale::ZhCn);
        assert_eq!(rec_alert_title_zh, "录音中麦克风已断开");
        assert_eq!(
            rec_alert_msg_zh,
            Locale::ZhCn.t().auto_record_recording_mic_interrupted_desc
        );

        // 7. Onboarding auto step copy and Windows Sound settings pane routing.
        assert_eq!(
            missing_mic_settings_pane(&status),
            crate::platform::SystemSettingsPane::SystemAudioRecording
        );
        assert_eq!(
            onboarding_auto_step_desc(&status, Locale::En),
            Locale::En.t().setup_step_auto_paused_desc
        );
        assert_eq!(
            onboarding_auto_step_desc(&status, Locale::ZhCn),
            Locale::ZhCn.t().setup_step_auto_paused_desc
        );

        // 8. Render/output 0x80070490 text is NOT localized as missing-mic error.
        let render_err = "failed to start Windows Device Loopback fallback: failed to open default Windows audio endpoint: Windows returned an error: 找不到元素。 (0x80070490)";
        assert_eq!(Locale::En.localize_runtime_error(render_err), render_err);
        assert_eq!(Locale::ZhCn.localize_runtime_error(render_err), render_err);
    }

    #[test]
    fn zero_choice_loopback_onboarding_capabilities_and_macos_tcc_waiting_copy() {
        use heard_recorder::runtime::MacosTccReadiness;
        use heard_recorder::uploader::ServerCapabilities;

        // 1. Default SettingsDraft prefills http://127.0.0.1:4327 and auto_detect=true.
        let draft = SettingsDraft::from_config(&RecorderConfig::default());
        assert_eq!(draft.server_url, "http://127.0.0.1:4327");
        assert!(draft.auto_detect);

        // 2. Scenario 1 loopback auto-discovered token marks server setup complete and uses clear
        // EN & ZH labels instead of misleading "not set".
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("http://127.0.0.1:8080".to_owned());
        status.auth_token_configured = true;
        status.loopback_token_discovered = true;
        status.auto_detect = true;

        let checklist = OnboardingChecklistState::from_status(&status);
        assert!(checklist.server_done);
        assert!(checklist.auto_done);
        assert!(checklist.is_complete());
        let tray = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(!tray.needs_server_setup);

        assert_eq!(
            draft.token_status_label_with_loopback(false, true, Locale::En),
            "Access token (auto-discovered from local server)"
        );
        assert_eq!(
            draft.token_status_label_with_loopback(false, true, Locale::ZhCn),
            "访问 Token（已自动发现本机服务端密钥）"
        );

        // 3. macOS ungranted TCC with auto_detect=true shows honest waiting-for-permission hint.
        status.macos_tcc = Some(MacosTccReadiness {
            microphone_status: "Not Determined".to_owned(),
            microphone_authorized: false,
            tap_api_supported: true,
            tap_bundle_id_filter_supported: false,
            system_audio_permission_note: String::new(),
            bundle_id: "app.heard.desktop".to_owned(),
            signing_status: "signed".to_owned(),
            usage_descriptions_present: true,
            audio_process_count: 0,
        });
        let waiting_en = auto_detect_card_presentation(&status, Locale::En);
        assert!(waiting_en.is_warning);
        assert_eq!(
            waiting_en.description,
            Locale::En.t().auto_record_on_waiting_tcc_desc
        );
        let waiting_zh = auto_detect_card_presentation(&status, Locale::ZhCn);
        assert!(waiting_zh.is_warning);
        assert_eq!(
            waiting_zh.description,
            Locale::ZhCn.t().auto_record_on_waiting_tcc_desc
        );

        // 4. ConnectionTestDisplay formats ServerCapabilities in EN and ZH.
        let report_local = ServerConnectionReport {
            normalized_url: Some("http://127.0.0.1:8080".to_owned()),
            status: ConnectionCheckStatus::Connected { latency_ms: 14 },
            capabilities: Some(ServerCapabilities {
                version: "0.2.0".to_owned(),
                max_upload_bytes: 536_870_912,
                timezone: "Asia/Shanghai".to_owned(),
                asr_configured: true,
                asr_backend: "local_infer".to_owned(),
                local_infer_active: true,
                local_infer_online: true,
                local_infer: None,
                llm_configured: false,
                correction_enabled: false,
                embedding_configured: false,
                voiceprint_enabled: true,
            }),
        };
        assert_eq!(
            ConnectionTestDisplay::from_report(&report_local, Locale::En).message,
            "Connected (14ms) · v0.2.0 · Local ASR online · Voiceprint on"
        );
        assert_eq!(
            ConnectionTestDisplay::from_report(&report_local, Locale::ZhCn).message,
            "已连接（14ms） · v0.2.0 · 本地转写在线 · 声纹已开启"
        );

        let report_no_asr = ServerConnectionReport {
            normalized_url: Some("http://127.0.0.1:8080".to_owned()),
            status: ConnectionCheckStatus::Connected { latency_ms: 8 },
            capabilities: Some(ServerCapabilities {
                version: "v0.2.0".to_owned(),
                max_upload_bytes: 536_870_912,
                timezone: "UTC".to_owned(),
                asr_configured: false,
                asr_backend: String::new(),
                local_infer_active: false,
                local_infer_online: false,
                local_infer: None,
                llm_configured: false,
                correction_enabled: false,
                embedding_configured: false,
                voiceprint_enabled: false,
            }),
        };
        assert_eq!(
            ConnectionTestDisplay::from_report(&report_no_asr, Locale::En).message,
            "Connected (8ms) · v0.2.0 · ASR not configured"
        );
        assert_eq!(
            ConnectionTestDisplay::from_report(&report_no_asr, Locale::ZhCn).message,
            "已连接（8ms） · v0.2.0 · 未配置转写"
        );
    }

    #[test]
    fn open_on_launch_opens_for_missing_mic_permission_but_not_disabled_auto_detect() {
        use heard_recorder::runtime::MacosTccReadiness;

        // Scenario 1 zero-config macOS first launch: server + loopback token ready, mic not yet granted.
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("http://127.0.0.1:8080".to_owned());
        status.auth_token_configured = true;
        status.loopback_token_discovered = true;
        status.auto_detect = true;
        status.macos_tcc = Some(MacosTccReadiness {
            microphone_status: "Not Determined".to_owned(),
            microphone_authorized: false,
            tap_api_supported: true,
            tap_bundle_id_filter_supported: false,
            system_audio_permission_note: String::new(),
            bundle_id: "app.heard.desktop".to_owned(),
            signing_status: "signed".to_owned(),
            usage_descriptions_present: true,
            audio_process_count: 0,
        });
        assert!(
            should_open_settings_on_launch(false, &status),
            "Scenario 1 first launch with ungranted macOS mic permission must open Settings"
        );

        // Once mic is granted, Settings stays closed even if user intentionally disabled auto_detect.
        status.macos_tcc.as_mut().unwrap().microphone_authorized = true;
        status.macos_tcc.as_mut().unwrap().microphone_status = "Authorized".to_owned();
        status.auto_detect = false;
        assert!(
            !should_open_settings_on_launch(false, &status),
            "intentional auto_detect=false must NOT reopen Settings on launch"
        );
        assert!(
            should_open_settings_on_launch(true, &status),
            "explicit force_open CLI flag must open Settings"
        );
    }

    #[test]
    fn tray_surfaces_waiting_for_macos_tcc_and_updates_render_key_when_granted() {
        use heard_recorder::runtime::MacosTccReadiness;

        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("http://127.0.0.1:8080".to_owned());
        status.auth_token_configured = true;
        status.auto_detect = true;
        status.macos_tcc = Some(MacosTccReadiness {
            microphone_status: "Not Determined".to_owned(),
            microphone_authorized: false,
            tap_api_supported: true,
            tap_bundle_id_filter_supported: false,
            system_audio_permission_note: String::new(),
            bundle_id: "app.heard.desktop".to_owned(),
            signing_status: "signed".to_owned(),
            usage_descriptions_present: true,
            audio_process_count: 0,
        });

        let key_before = TrayRenderKey::from_state(&status, false, None, false, Locale::En);
        assert!(key_before.waiting_for_macos_tcc);

        let pres_en = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(pres_en.waiting_for_macos_tcc);
        assert_eq!(
            pres_en.title_runs,
            vec![("⚠".to_owned(), Some(TRAY_AMBER_HEX))]
        );
        assert_eq!(pres_en.status_menu_label, Locale::En.t().tray_status_waiting_tcc);
        assert_eq!(pres_en.badge_text, Locale::En.t().badge_waiting_tcc);
        assert_eq!(pres_en.badge_tone, StatusTone::Warning);
        assert!(pres_en.tooltip.contains(Locale::En.t().tray_tooltip_waiting_tcc));

        let pres_zh = TrayPresentation::from_status_for_os(&status, false, None, Locale::ZhCn);
        assert!(pres_zh.waiting_for_macos_tcc);
        assert_eq!(pres_zh.status_menu_label, Locale::ZhCn.t().tray_status_waiting_tcc);
        assert_eq!(pres_zh.badge_text, Locale::ZhCn.t().badge_waiting_tcc);

        // Flip TCC to authorized -> render key changes so macOS tray refreshes immediately.
        status.macos_tcc.as_mut().unwrap().microphone_authorized = true;
        status.macos_tcc.as_mut().unwrap().microphone_status = "Authorized".to_owned();
        let key_after = TrayRenderKey::from_state(&status, false, None, false, Locale::En);
        assert!(!key_after.waiting_for_macos_tcc);
        assert_ne!(key_before, key_after);

        let pres_ready = TrayPresentation::from_status_for_os(&status, false, None, Locale::En);
        assert!(!pres_ready.waiting_for_macos_tcc);
        assert!(pres_ready.title_runs.is_empty());
        assert_eq!(pres_ready.badge_tone, StatusTone::Idle);
    }

    #[test]
    fn draft_uses_discovered_loopback_token_gates_on_draft_server_url() {
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("http://127.0.0.1:4327".to_owned());
        status.auth_token_configured = true;
        status.loopback_token_discovered = true;

        let mut draft = SettingsDraft::from_config(&RecorderConfig::default());
        assert!(
            draft_uses_discovered_loopback_token(&draft, &status),
            "default loopback draft URL should show auto-discovered local token"
        );

        // Switching draft Server URL to a remote host immediately disables the loopback label.
        draft.server_url = "https://heard.example.com".to_owned();
        assert!(
            !draft_uses_discovered_loopback_token(&draft, &status),
            "remote draft URL must not show auto-discovered local token"
        );

        // Clearing draft Server URL (when no CLI override is active) also disables it.
        draft.server_url.clear();
        assert!(
            !draft_uses_discovered_loopback_token(&draft, &status),
            "empty draft URL must not show auto-discovered local token"
        );

        // With CLI/env loopback override active and empty draft URL, effective URL is loopback.
        status.server_url_override_active = true;
        assert!(draft_uses_discovered_loopback_token(&draft, &status));
    }

    #[test]
    fn clear_explicitly_probe_token_discovers_loopback_only() {
        use std::sync::atomic::{AtomicU64, Ordering};
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-clear-probe-{}-{id}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        heard_recorder::meta::write_atomic_file_with_mode(
            &dir.join("auth_token"),
            b"local-loopback-clear-tok\n",
            Some(0o600),
        )
        .unwrap();

        assert_eq!(
            resolve_clear_explicitly_probe_token("http://127.0.0.1:8080", &dir).as_deref(),
            Some("local-loopback-clear-tok")
        );
        assert_eq!(
            resolve_clear_explicitly_probe_token("https://heard.example.com", &dir),
            None
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[allow(clippy::too_many_arguments)]
    fn flush_snap(
        seq: u64,
        trigger_seq: u64,
        uploaded: usize,
        retryable_failed: usize,
        permanent_failed: usize,
        remaining_pending: usize,
        remaining_failed: usize,
        last_error_kind: Option<&str>,
    ) -> OutboxFlushSnapshot {
        OutboxFlushSnapshot {
            seq,
            trigger_seq,
            ignore_backoff: true,
            attempted: uploaded + retryable_failed + permanent_failed,
            uploaded,
            deduplicated: 0,
            retryable_failed,
            permanent_failed,
            remaining_pending,
            remaining_failed,
            completed_at: "2026-12-20T00:00:00Z".to_owned(),
            last_error_kind: last_error_kind.map(str::to_owned),
            error: None,
        }
    }

    #[test]
    fn outbox_flush_ui_transitions_flush_to_empty_en_and_zh() {
        for locale in [Locale::En, Locale::ZhCn] {
            let mut status = sample_status();
            status.server_configured = true;
            status.outbox_pending = 2;

            let mut ui = OutboxFlushUiState::default();
            assert!(ui.can_trigger_flush(&status));

            // 1. User clicks Upload Now -> immediate "requested" copy (never claims success).
            let req_id = ui.begin_request(false).expect("request starts");
            assert!(ui.is_active());
            assert!(ui.should_show_uploading(&status));
            assert!(!ui.can_trigger_flush(&status));
            let d_req = ui.display_for(locale, &status).expect("requested display");
            assert_eq!(d_req.tone, OutboxFlushTone::Normal);
            assert_eq!(d_req.message, locale.t().feedback_outbox_flush_requested);

            // Duplicate rapid click while in flight is ignored cleanly.
            assert_eq!(ui.begin_request(false), None);

            // 2. Runtime accepts request with trigger_seq = 1 and starts uploading.
            status.outbox_flushing = true;
            let tr_acc = ui
                .on_request_accepted(req_id, 1, &status, locale)
                .expect("accepted");
            assert_eq!(
                tr_acc,
                OutboxFlushTransition::InProgress {
                    display: OutboxFlushDisplay {
                        tone: OutboxFlushTone::Normal,
                        message: locale.t().feedback_outbox_flush_triggered.to_owned(),
                    },
                    from_tray: false,
                    owns_bottom_bar: true,
                }
            );

            // 3. Background uploader drains both items -> status_update automatically finishes UI.
            status.outbox_flushing = false;
            status.outbox_pending = 0;
            status.last_outbox_flush = Some(flush_snap(1, 1, 2, 0, 0, 0, 0, None));
            let tr_done = ui
                .reconcile_status(&status, locale)
                .expect("flush-to-empty completion");
            match tr_done {
                OutboxFlushTransition::Finished {
                    display,
                    from_tray,
                    owns_bottom_bar,
                } => {
                    assert!(!from_tray);
                    assert!(owns_bottom_bar);
                    assert_eq!(display.tone, OutboxFlushTone::Normal);
                    assert_ne!(display.message, locale.t().feedback_outbox_flush_triggered);
                    assert_ne!(display.message, locale.t().feedback_outbox_flush_requested);
                    match locale {
                        Locale::En => assert!(display.message.contains("Upload complete (2")),
                        Locale::ZhCn => assert!(display.message.contains("上传完成（已上传 2")),
                    }
                }
                other => panic!("expected Finished, got {other:?}"),
            }
            assert!(!ui.is_active());
            assert!(!ui.should_show_uploading(&status));
        }
    }

    #[test]
    fn outbox_flush_ui_handles_partial_failure_and_offline_retry_en_and_zh() {
        for locale in [Locale::En, Locale::ZhCn] {
            // Partial permanent failure (1 uploaded, 1 permanently failed) from Tray.
            let mut status = sample_status();
            status.server_configured = true;
            status.outbox_pending = 2;
            let mut ui = OutboxFlushUiState::default();
            let req_id = ui.begin_request(true).unwrap();
            let _ = ui.on_request_accepted(req_id, 1, &status, locale);

            status.outbox_flushing = false;
            status.outbox_pending = 0;
            status.outbox_failed = 1;
            status.last_outbox_flush = Some(flush_snap(
                1,
                1,
                1,
                0,
                1,
                0,
                1,
                Some("http_413_payload_too_large"),
            ));
            let tr_partial = ui
                .reconcile_status(&status, locale)
                .expect("partial failure transition");
            match tr_partial {
                OutboxFlushTransition::Finished {
                    display,
                    from_tray,
                    owns_bottom_bar,
                } => {
                    assert!(from_tray);
                    assert!(owns_bottom_bar);
                    assert_eq!(display.tone, OutboxFlushTone::Error);
                    assert_ne!(display.message, locale.t().feedback_outbox_flush_triggered);
                    match locale {
                        Locale::En => {
                            assert!(display.message.contains("Uploaded 1"));
                            assert!(display.message.contains("1 failed permanently"));
                        }
                        Locale::ZhCn => {
                            assert!(display.message.contains("已上传 1 条"));
                            assert!(display.message.contains("1 条上传失败"));
                        }
                    }
                }
                other => panic!("expected Finished, got {other:?}"),
            }

            // Offline retry (server unreachable) -> Warning tone, then auto-clears on later recovery.
            let mut status2 = sample_status();
            status2.server_configured = true;
            status2.outbox_pending = 2;
            let mut ui2 = OutboxFlushUiState::default();
            let req2 = ui2.begin_request(false).unwrap();
            // Rapid duplicate click from tray upgrades tray notification flag without duplicating.
            assert_eq!(ui2.begin_request(true), None);
            let _ = ui2.on_request_accepted(req2, 2, &status2, locale);

            status2.outbox_flushing = false;
            status2.last_outbox_flush = Some(flush_snap(
                2,
                2,
                0,
                2,
                0,
                2,
                0,
                Some("network_or_io_error"),
            ));
            let tr_offline = ui2
                .reconcile_status(&status2, locale)
                .expect("offline retry transition");
            match tr_offline {
                OutboxFlushTransition::Finished {
                    display,
                    from_tray,
                    owns_bottom_bar,
                } => {
                    assert!(from_tray);
                    assert!(owns_bottom_bar);
                    assert_eq!(display.tone, OutboxFlushTone::Warning);
                    match locale {
                        Locale::En => {
                            assert!(display.message.contains("unreachable"));
                            assert!(display.message.contains("2 recordings"));
                        }
                        Locale::ZhCn => {
                            assert!(display.message.contains("暂不可达"));
                            assert!(display.message.contains("2 条录音"));
                        }
                    }
                }
                other => panic!("expected Finished warning, got {other:?}"),
            }

            // Background periodic retry later succeeds -> automatically updates offline warning to complete.
            status2.outbox_pending = 0;
            status2.last_outbox_flush = Some(flush_snap(3, 2, 2, 0, 0, 0, 0, None));
            let tr_recovered = ui2
                .reconcile_status(&status2, locale)
                .expect("background recovery updates stale offline warning");
            match tr_recovered {
                OutboxFlushTransition::Finished { display, .. } => {
                    assert_eq!(display.tone, OutboxFlushTone::Normal);
                }
                other => panic!("expected Finished normal on recovery, got {other:?}"),
            }

            // Auth failure (401) produces Error tone instead of generic unreachable copy.
            let mut status3 = sample_status();
            status3.server_configured = true;
            status3.outbox_pending = 1;
            let mut ui3 = OutboxFlushUiState::default();
            let req3 = ui3.begin_request(false).unwrap();
            let _ = ui3.on_request_accepted(req3, 3, &status3, locale);
            status3.last_outbox_flush = Some(flush_snap(
                4,
                3,
                0,
                1,
                0,
                1,
                0,
                Some("http_401_unauthorized"),
            ));
            let tr_auth = ui3.reconcile_status(&status3, locale).unwrap();
            match tr_auth {
                OutboxFlushTransition::Finished { display, .. } => {
                    assert_eq!(display.tone, OutboxFlushTone::Error);
                    match locale {
                        Locale::En => assert!(display.message.contains("authentication failed")),
                        Locale::ZhCn => assert!(display.message.contains("鉴权失败")),
                    }
                }
                other => panic!("expected Finished auth error, got {other:?}"),
            }
        }
    }

    #[test]
    fn outbox_flush_ui_handles_fast_completion_before_accept_and_server_clear() {
        let mut status = sample_status();
        status.server_configured = true;
        status.outbox_pending = 1;

        let mut ui = OutboxFlushUiState::default();
        let req_id = ui.begin_request(false).unwrap();

        // Status broadcast arrives BEFORE on_request_accepted returns to UI thread.
        status.outbox_flushing = false;
        status.outbox_pending = 0;
        status.last_outbox_flush = Some(flush_snap(1, 1, 1, 0, 0, 0, 0, None));
        assert_eq!(ui.reconcile_status(&status, Locale::En), None);

        // When on_request_accepted arrives, it immediately resolves to Finished (never stuck!).
        let tr = ui
            .on_request_accepted(req_id, 1, &status, Locale::En)
            .expect("must immediately resolve already-completed flush");
        match tr {
            OutboxFlushTransition::Finished { display, .. } => {
                assert_eq!(display.tone, OutboxFlushTone::Normal);
                assert!(display.message.contains("1 recording uploaded"));
            }
            other => panic!("expected immediate Finished, got {other:?}"),
        }
        assert!(!ui.is_active());

        // Clearing server_configured while a flush is in flight clears active state cleanly.
        let mut ui2 = OutboxFlushUiState::default();
        let req2 = ui2.begin_request(false).unwrap();
        let mut st2 = sample_status();
        st2.server_configured = true;
        st2.outbox_pending = 1;
        let _ = ui2.on_request_accepted(req2, 5, &st2, Locale::ZhCn);
        st2.server_configured = false;
        assert_eq!(
            ui2.reconcile_status(&st2, Locale::ZhCn),
            Some(OutboxFlushTransition::Cleared)
        );
        assert!(!ui2.is_active());
    }

    #[test]
    fn outbox_flush_ui_relinquishes_bottom_bar_and_blocks_background_overwrite_en_and_zh() {
        for locale in [Locale::En, Locale::ZhCn] {
            // Case 1: Save error takes over bottom bar while a tray flush is in flight -> flush
            // finishes cleanly without reclaiming bottom bar, and later background failures emit
            // no transition at all.
            let mut status = sample_status();
            status.server_configured = true;
            status.outbox_pending = 1;
            status.outbox_flushing = true;

            let mut ui = OutboxFlushUiState::default();
            let req_id = ui.begin_request(true).expect("start flush");
            let tr_acc = ui
                .on_request_accepted(req_id, 1, &status, locale)
                .expect("accepted");
            assert!(matches!(
                tr_acc,
                OutboxFlushTransition::InProgress {
                    from_tray: true,
                    owns_bottom_bar: true,
                    ..
                }
            ));

            // Unrelated Save error takes over the bottom bar while flush is still active.
            ui.relinquish_bottom_bar();
            assert!(
                ui.is_active(),
                "relinquishing bottom bar must keep upload button disabled while in flight"
            );

            // Manual flush succeeds cleanly -> must report owns_bottom_bar=false and leave phase=None.
            status.outbox_flushing = false;
            status.outbox_pending = 0;
            status.last_outbox_flush = Some(flush_snap(1, 1, 1, 0, 0, 0, 0, None));
            let tr_done = ui
                .reconcile_status(&status, locale)
                .expect("manual completion transition");
            assert!(matches!(
                tr_done,
                OutboxFlushTransition::Finished {
                    display: OutboxFlushDisplay {
                        tone: OutboxFlushTone::Normal,
                        ..
                    },
                    from_tray: true,
                    owns_bottom_bar: false,
                }
            ));
            assert!(!ui.is_active());

            // Subsequent unrelated automatic background retry fails offline -> must emit None so
            // the unresolved Save error on the bottom bar is never clobbered.
            status.outbox_pending = 1;
            status.last_outbox_flush = Some(flush_snap(
                2,
                1,
                0,
                1,
                0,
                1,
                0,
                Some("network_or_io_error"),
            ));
            assert_eq!(
                ui.reconcile_status(&status, locale),
                None,
                "background retry after superseded flush must not emit a transition ({locale:?})"
            );

            // Case 2: In-flight tray flush relinquished to Save error, then the flush itself ends
            // in Warning (offline retry). Bottom bar stays unowned across retries and recovery.
            let mut ui2 = OutboxFlushUiState::default();
            let mut st2 = sample_status();
            st2.server_configured = true;
            st2.outbox_pending = 1;
            st2.outbox_flushing = true;
            let req2 = ui2.begin_request(true).unwrap();
            let _ = ui2.on_request_accepted(req2, 3, &st2, locale);
            ui2.relinquish_bottom_bar();

            st2.outbox_flushing = false;
            st2.last_outbox_flush = Some(flush_snap(
                3,
                3,
                0,
                1,
                0,
                1,
                0,
                Some("network_or_io_error"),
            ));
            let tr_warn = ui2.reconcile_status(&st2, locale).unwrap();
            assert!(matches!(
                tr_warn,
                OutboxFlushTransition::Finished {
                    display: OutboxFlushDisplay {
                        tone: OutboxFlushTone::Warning,
                        ..
                    },
                    from_tray: true,
                    owns_bottom_bar: false,
                }
            ));

            // Later background retry recovers cleanly -> tray clears (owns_bottom_bar=false,
            // from_tray=false), and any subsequent unrelated flush emits None.
            st2.outbox_pending = 0;
            st2.last_outbox_flush = Some(flush_snap(4, 3, 1, 0, 0, 0, 0, None));
            let tr_rec = ui2.reconcile_status(&st2, locale).unwrap();
            assert!(matches!(
                tr_rec,
                OutboxFlushTransition::Finished {
                    display: OutboxFlushDisplay {
                        tone: OutboxFlushTone::Normal,
                        ..
                    },
                    from_tray: false,
                    owns_bottom_bar: false,
                }
            ));

            st2.outbox_pending = 1;
            st2.last_outbox_flush = Some(flush_snap(
                5,
                3,
                0,
                1,
                0,
                1,
                0,
                Some("network_or_io_error"),
            ));
            assert_eq!(ui2.reconcile_status(&st2, locale), None);

            // Case 3: Relinquishing after Completed clears tracking immediately.
            let mut ui3 = OutboxFlushUiState::default();
            let mut st3 = sample_status();
            st3.server_configured = true;
            st3.outbox_pending = 1;
            let req3 = ui3.begin_request(false).unwrap();
            st3.last_outbox_flush = Some(flush_snap(6, 4, 1, 0, 0, 0, 0, None));
            let _ = ui3.on_request_accepted(req3, 4, &st3, locale);
            ui3.relinquish_bottom_bar();
            st3.last_outbox_flush = Some(flush_snap(
                7,
                4,
                0,
                1,
                0,
                1,
                0,
                Some("network_or_io_error"),
            ));
            assert_eq!(ui3.reconcile_status(&st3, locale), None);
        }
    }

    #[test]
    fn outbox_flush_display_and_ui_respect_remaining_failed_en_and_zh() {
        for locale in [Locale::En, Locale::ZhCn] {
            // 1. Manual flush gets 413 (permanent_failed=1) + 503 (retryable_failed=1).
            let mut status = sample_status();
            status.server_configured = true;
            status.outbox_pending = 2;
            let mut ui = OutboxFlushUiState::default();
            let req_id = ui.begin_request(true).unwrap();
            let _ = ui.on_request_accepted(req_id, 1, &status, locale);

            status.outbox_flushing = false;
            status.outbox_pending = 1;
            status.outbox_failed = 1;
            status.last_outbox_flush = Some(flush_snap(
                1,
                1,
                0,
                1,
                1,
                1,
                1,
                Some("http_503_service_unavailable"),
            ));
            let tr_first = ui.reconcile_status(&status, locale).unwrap();
            assert!(matches!(
                tr_first,
                OutboxFlushTransition::Finished {
                    display: OutboxFlushDisplay {
                        tone: OutboxFlushTone::Error,
                        ..
                    },
                    from_tray: true,
                    owns_bottom_bar: true,
                }
            ));

            // 2. Background retry succeeds for the 503 item, leaving the 413 item permanently
            // failed in outbox: permanent_failed=0, remaining_pending=0, remaining_failed=1.
            // Must render Warning partial-failure copy (NEVER Normal "Upload complete"/"上传完成").
            status.outbox_pending = 0;
            status.outbox_failed = 1;
            status.last_outbox_flush = Some(flush_snap(2, 1, 1, 0, 0, 0, 1, None));
            let tr_recovered = ui
                .reconcile_status(&status, locale)
                .expect("retry recovery with remaining_failed must emit transition");
            match tr_recovered {
                OutboxFlushTransition::Finished {
                    display,
                    from_tray,
                    owns_bottom_bar,
                } => {
                    assert!(!from_tray);
                    assert!(owns_bottom_bar);
                    assert_eq!(
                        display.tone,
                        OutboxFlushTone::Warning,
                        "remaining_failed > 0 must never be Normal ({locale:?}): {}",
                        display.message
                    );
                    match locale {
                        Locale::En => {
                            assert!(!display.message.contains("Upload complete"));
                            assert!(display.message.contains("Uploaded 1"));
                            assert!(display.message.contains("1 recording still failed"));
                        }
                        Locale::ZhCn => {
                            assert!(!display.message.contains("上传完成"));
                            assert!(display.message.contains("已上传 1 条"));
                            assert!(display.message.contains("仍有 1 条永久失败"));
                        }
                    }
                }
                other => panic!("expected Finished Warning, got {other:?}"),
            }

            // 3. Zero uploaded, zero pending, multiple remaining_failed -> Warning with count.
            let d_zero_up = OutboxFlushDisplay::from_snapshot(
                &flush_snap(3, 1, 0, 0, 0, 0, 2, None),
                locale,
            );
            assert_eq!(d_zero_up.tone, OutboxFlushTone::Warning);
            match locale {
                Locale::En => {
                    assert!(!d_zero_up.message.contains("Upload complete"));
                    assert!(d_zero_up.message.contains("2 recordings still failed"));
                }
                Locale::ZhCn => {
                    assert!(!d_zero_up.message.contains("上传完成"));
                    assert!(d_zero_up.message.contains("仍有 2 条永久失败"));
                }
            }

            // 4. Uploaded + remaining_pending > 0 + remaining_failed > 0 -> Warning (not Normal).
            let d_mixed = OutboxFlushDisplay::from_snapshot(
                &flush_snap(4, 1, 1, 0, 0, 2, 1, None),
                locale,
            );
            assert_eq!(d_mixed.tone, OutboxFlushTone::Warning);
            match locale {
                Locale::En => {
                    assert!(d_mixed.message.contains("Uploaded 1"));
                    assert!(d_mixed.message.contains("2 waiting"));
                    assert!(d_mixed.message.contains("1 recording still failed"));
                }
                Locale::ZhCn => {
                    assert!(d_mixed.message.contains("已上传 1 条"));
                    assert!(d_mixed.message.contains("2 条等待上传"));
                    assert!(d_mixed.message.contains("仍有 1 条永久失败"));
                }
            }

            // 5. RequestFailed must not auto-clear while remaining_failed > 0, and clears once 0.
            let mut ui_fail = OutboxFlushUiState::default();
            let req_f = ui_fail.begin_request(true).unwrap();
            let _ = ui_fail.on_request_failed(req_f, "runtime channel closed".to_owned(), locale);
            let mut st_f = sample_status();
            st_f.server_configured = true;
            st_f.outbox_failed = 1;
            st_f.last_outbox_flush = Some(flush_snap(5, 1, 1, 0, 0, 0, 1, None));
            assert_eq!(
                ui_fail.reconcile_status(&st_f, locale),
                None,
                "RequestFailed must not clear while remaining_failed > 0"
            );
            st_f.outbox_failed = 0;
            st_f.last_outbox_flush = Some(flush_snap(6, 1, 0, 0, 0, 0, 0, None));
            assert_eq!(
                ui_fail.reconcile_status(&st_f, locale),
                Some(OutboxFlushTransition::Cleared)
            );
        }
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn desktop_outbox_flush_live_offline_to_online_transitions_under_2s() {
        use heard_recorder::chunker::{ChunkedSessionConfig, ChunkedSessionWriter};
        use heard_recorder::runtime::{RecorderRuntime, RuntimeStartupArgs};
        use std::io::{Read, Write};
        use std::net::TcpListener;
        use std::sync::atomic::{AtomicU64, Ordering};
        use std::sync::{Arc, mpsc};
        use std::thread;

        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-desktop-live-flush-{}-{id}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();

        let port = {
            let l = TcpListener::bind("127.0.0.1:0").unwrap();
            l.local_addr().unwrap().port()
        };

        let mut sids = Vec::new();
        for app in ["zoom", "feishu"] {
            let cfg = ChunkedSessionConfig::new(dir.clone(), app, 8_000, 60);
            let mut w = ChunkedSessionWriter::create(cfg).unwrap();
            w.write_frame(200, -200).unwrap();
            let sealed = w.finish_and_seal().unwrap().expect("sealed");
            sids.push(sealed.session_client_id);
        }

        RecorderConfig {
            server_url: Some(format!("http://127.0.0.1:{port}")),
            auth_token: Some("tok-live-desktop".to_owned()),
            retain_uploaded: true,
            ..RecorderConfig::default()
        }
        .save(&dir)
        .unwrap();

        let runtime = RecorderRuntime::spawn(RuntimeStartupArgs::new(dir.clone())).unwrap();
        let (tx, rx) = mpsc::channel::<RuntimeStatusSnapshot>();
        runtime.subscribe_status(Arc::new(move |snap| {
            let _ = tx.send(snap.clone());
        }));

        // Step 1 (Offline): Click "立即上传" while server is unreachable -> must leave "正在上传…"
        // within < 2s and show offline retry warning.
        let mut ui = OutboxFlushUiState::default();
        let req_off = ui.begin_request(false).unwrap();
        let trigger_off = runtime.request_outbox_flush().unwrap();
        let mut off_transition =
            ui.on_request_accepted(req_off, trigger_off, &runtime.status_snapshot(), Locale::ZhCn);
        let t_off = Instant::now();
        while !matches!(off_transition, Some(OutboxFlushTransition::Finished { .. })) {
            assert!(
                t_off.elapsed() < Duration::from_secs(2),
                "offline flush UI stayed stuck > 2s; status={:?}",
                runtime.status_snapshot()
            );
            let snap = rx
                .recv_timeout(Duration::from_millis(100))
                .unwrap_or_else(|_| runtime.status_snapshot());
            if let Some(tr) = ui.reconcile_status(&snap, Locale::ZhCn) {
                off_transition = Some(tr);
            }
        }
        match off_transition.unwrap() {
            OutboxFlushTransition::Finished { display, .. } => {
                assert_eq!(display.tone, OutboxFlushTone::Warning);
                assert!(
                    display.message.contains("暂不可达"),
                    "unexpected offline ZH copy: {}",
                    display.message
                );
            }
            other => panic!("expected Finished warning, got {other:?}"),
        }

        // Step 2 (Online): Start local mock HTTP server returning 201 for both .ogg uploads,
        // click "立即上传", and verify UI exits "正在上传…" within < 2s when outbox_pending == 0.
        let listener = TcpListener::bind(("127.0.0.1", port)).unwrap();
        let server = thread::spawn(move || {
            for idx in 0..2 {
                let (mut stream, _) = listener.accept().unwrap();
                let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
                let mut header_buf = Vec::new();
                let mut tmp = [0u8; 4096];
                let mut content_len = 0usize;
                let mut body_start = None;
                while body_start.is_none() {
                    let n = stream.read(&mut tmp).unwrap_or(0);
                    if n == 0 {
                        break;
                    }
                    header_buf.extend_from_slice(&tmp[..n]);
                    if let Some(pos) = header_buf.windows(4).position(|w| w == b"\r\n\r\n") {
                        let hdr = String::from_utf8_lossy(&header_buf[..pos]);
                        for line in hdr.lines() {
                            if let Some(v) = line
                                .strip_prefix("Content-Length:")
                                .or_else(|| line.strip_prefix("content-length:"))
                            {
                                content_len = v.trim().parse().unwrap_or(0);
                            }
                        }
                        if hdr.to_ascii_lowercase().contains("expect: 100-continue") {
                            let _ = stream.write_all(b"HTTP/1.1 100 Continue\r\n\r\n");
                            let _ = stream.flush();
                        }
                        body_start = Some(pos + 4);
                    }
                }
                if let Some(start) = body_start {
                    let mut already = header_buf.len().saturating_sub(start);
                    while already < content_len {
                        let n = stream.read(&mut tmp).unwrap_or(0);
                        if n == 0 {
                            break;
                        }
                        already += n;
                    }
                }
                let body = format!(
                    r#"{{"session_id":"live-s-{idx}","job_id":"live-j-{idx}","deduplicated":false,"status":"queued"}}"#
                );
                let resp = format!(
                    "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
                let _ = stream.write_all(resp.as_bytes());
                let _ = stream.flush();
            }
        });

        let t_online = Instant::now();
        let req_on = ui.begin_request(false).unwrap();
        let trigger_on = runtime.request_outbox_flush().unwrap();
        let mut on_transition =
            ui.on_request_accepted(req_on, trigger_on, &runtime.status_snapshot(), Locale::ZhCn);
        while !matches!(on_transition, Some(OutboxFlushTransition::Finished { .. })) {
            assert!(
                t_online.elapsed() < Duration::from_secs(2),
                "online flush UI stayed stuck on 正在上传… > 2s; status={:?}",
                runtime.status_snapshot()
            );
            let snap = rx
                .recv_timeout(Duration::from_millis(50))
                .unwrap_or_else(|_| runtime.status_snapshot());
            if let Some(tr) = ui.reconcile_status(&snap, Locale::ZhCn) {
                on_transition = Some(tr);
            }
        }
        let elapsed = t_online.elapsed();
        assert!(elapsed < Duration::from_secs(2));
        match on_transition.unwrap() {
            OutboxFlushTransition::Finished { display, .. } => {
                assert_eq!(display.tone, OutboxFlushTone::Normal);
                assert_ne!(display.message, Locale::ZhCn.t().feedback_outbox_flush_triggered);
                assert!(
                    display.message.contains("上传完成（已上传 2 条录音）"),
                    "unexpected ZH completion copy: {}",
                    display.message
                );
            }
            other => panic!("expected Finished normal, got {other:?}"),
        }
        assert_eq!(runtime.status_snapshot().outbox_pending, 0);
        assert!(!runtime.status_snapshot().outbox_flushing);
        server.join().unwrap();

        for sid in &sids {
            let retained = dir.join("uploaded").join(sid);
            assert!(retained.join("audio.ogg").is_file());
            assert!(retained.join("meta.json").is_file());
            assert!(!retained.join("upload_state.json").exists());
        }

        runtime.shutdown_and_join();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn external_cli_config_refresh_updates_non_credential_fields_without_clobbering_edits_or_leaking_credentials()
    {
        let initial = RecorderConfig {
            server_url: Some("https://old.example.com".to_owned()),
            auth_token: Some("old-secret-token".to_owned()),
            preroll_secs: 10,
            chunk_secs: 60,
            capture_meeting_window_title: false,
            ..RecorderConfig::default()
        };

        let mut form = SettingsFormState::from_load_result(Ok(initial));
        let original_fp = form.baseline.disk_credential_fingerprint.clone();

        // User has unsaved edits on `chunk_secs` and `auth_token_input`, while `preroll_secs`
        // and `capture_meeting_window_title` are untouched.
        form.edit_chunk_secs("120".to_owned());
        form.edit_auth_token_input("user-typing-new-token".to_owned());

        let external_disk = RecorderConfig {
            server_url: Some("https://cli-changed.example.com".to_owned()),
            auth_token: Some("cli-secret-token".to_owned()),
            preroll_secs: 25,
            chunk_secs: 45,
            capture_meeting_window_title: true,
            custom_blacklist: vec!["com.spotify.client".to_owned()],
            ..RecorderConfig::default()
        };

        let changed = form.merge_external_non_credential_reload(Ok(external_disk));
        assert!(changed);

        // Untouched non-credential fields refreshed cleanly:
        assert_eq!(form.draft.preroll_secs, "25");
        assert!(form.draft.capture_meeting_window_title);
        assert_eq!(form.draft.custom_blacklist, vec!["com.spotify.client"]);

        // User's unsaved edit on `chunk_secs` is preserved (not clobbered):
        assert_eq!(form.draft.chunk_secs, "120");
        assert_eq!(form.baseline.chunk_secs, 45);

        // Credential fields & stale-credential guard fingerprint are untouched and never leaked:
        assert_eq!(form.draft.server_url, "https://old.example.com");
        assert_eq!(form.draft.auth_token_input, "user-typing-new-token");
        assert!(!form.draft.auth_token_input.contains("cli-secret-token"));
        assert_eq!(form.baseline.disk_credential_fingerprint, original_fp);
    }

    #[test]
    fn summary_ready_notifier_fires_once_and_builds_canonical_detail_url() {
        let mut notifier = SummaryReadyNotifierState::default();
        let startup = RuntimeStartupArgs::new(PathBuf::from("/tmp/heard-summary-notifier-test"));
        let mut status = RuntimeStatusSnapshot::initial(&startup, &RecorderConfig::default(), true);
        status.recent_uploads = vec![heard_recorder::outbox::UploadedSessionRecord {
            session_client_id: "client-1".to_owned(),
            server_url: "https://heard.example.com/".to_owned(),
            session_id: "sess_99".to_owned(),
            job_id: "job_99".to_owned(),
            source_app: "zoom".to_owned(),
            title_hint: Some("Sprint Review".to_owned()),
            tags: vec!["eng".to_owned()],
            ended_at: None,
            uploaded_at: "2026-12-20T10:00:00Z".to_owned(),
            deduplicated: false,
            job_status: "running".to_owned(),
            job_stage: Some("summarizing".to_owned()),
            failed_stage: None,
            summary_title: None,
            summary_ready_notified: false,
            echo_detected: false,
            echo_segments_removed: 0,
            echo_bleed_ratio: 0.0,
            echo_tip_notified: false,
        }];
        assert_eq!(notifier.observe(&status), None);
        assert_eq!(latest_ready_summary_for_status(&status), None);

        status.recent_uploads[0].job_status = "done".to_owned();
        status.recent_uploads[0].summary_title = Some("Q4 Sprint Review".to_owned());

        let ev = notifier
            .observe(&status)
            .expect("must emit summary-ready event once when job reaches done");
        assert_eq!(ev.session_id, "sess_99");
        assert_eq!(ev.title, "Q4 Sprint Review");
        assert_eq!(
            notifier.observe(&status),
            None,
            "must not emit duplicate notification for the same session"
        );

        let ready = latest_ready_summary_for_status(&status).expect("latest ready summary");
        assert_eq!(
            crate::platform::build_session_detail_url(&ready.server_url, &ready.session_id)
                .unwrap(),
            "https://heard.example.com/#session=sess_99"
        );
    }

    #[test]
    fn upload_auth_failed_and_offline_alerts_localize_in_en_and_zh() {
        let auth_alert = PlatformAlert {
            kind: PlatformAlertKind::UploadAuthFailed,
            title: "Server Authentication Failed (401)".to_owned(),
            message: "401".to_owned(),
            silent_secs: None,
        };
        let offline_alert = PlatformAlert {
            kind: PlatformAlertKind::UploadServerOffline,
            title: "Offline".to_owned(),
            message: "offline".to_owned(),
            silent_secs: None,
        };
        let (en_auth_t, _) = localized_alert_display(&auth_alert, Locale::En);
        let (zh_auth_t, _) = localized_alert_display(&auth_alert, Locale::ZhCn);
        assert!(en_auth_t.contains("401"));
        assert!(zh_auth_t.contains("401"));

        let (en_off_t, _) = localized_alert_display(&offline_alert, Locale::En);
        let (zh_off_t, _) = localized_alert_display(&offline_alert, Locale::ZhCn);
        assert!(en_off_t.contains("Unreachable"));
        assert!(zh_off_t.contains("不可达"));

        let alerts = [offline_alert, auth_alert];
        let picked = primary_alert(&alerts).unwrap();
        assert_eq!(picked.kind, PlatformAlertKind::UploadAuthFailed);
    }

    #[test]
    fn quick_note_draft_into_quick_note_args_preserves_empty_title_for_clearing() {
        let cleared = QuickStartDraft {
            title_hint: "   ".to_owned(),
            tags_input: "eng, review".to_owned(),
        };
        assert_eq!(
            cleared.into_start_args(),
            (None, vec!["eng".to_owned(), "review".to_owned()])
        );
        assert_eq!(
            cleared.into_quick_note_args(),
            (Some(String::new()), vec!["eng".to_owned(), "review".to_owned()])
        );
    }

    #[test]
    fn merge_external_non_credential_reload_three_way_merges_set_fields() {
        let initial_disk = RecorderConfig {
            custom_blacklist: vec!["com.a".to_owned()],
            disabled_builtin_blacklist: vec!["spotify".to_owned()],
            meeting_whitelist: vec!["com.meet.a".to_owned()],
            disabled_builtin_meeting_apps: vec!["zoom".to_owned()],
            ..RecorderConfig::default()
        };
        let mut form = SettingsFormState::from_load_result(Ok(initial_disk.clone()));

        // User makes unsaved edits: adds `com.b` to custom_blacklist, removes `com.meet.a` and
        // adds `com.meet.b` in meeting_whitelist.
        form.draft.custom_blacklist = vec!["com.a".to_owned(), "com.b".to_owned()];
        form.draft.meeting_whitelist = vec!["com.meet.b".to_owned()];

        // Meanwhile an external CLI adds `com.cli` to custom_blacklist and `com.meet.cli` to
        // meeting_whitelist.
        let external_disk = RecorderConfig {
            custom_blacklist: vec!["com.a".to_owned(), "com.cli".to_owned()],
            disabled_builtin_blacklist: vec!["spotify".to_owned(), "music".to_owned()],
            meeting_whitelist: vec!["com.meet.a".to_owned(), "com.meet.cli".to_owned()],
            disabled_builtin_meeting_apps: vec!["zoom".to_owned()],
            ..initial_disk
        };

        assert!(form.merge_external_non_credential_reload(Ok(external_disk)));
        assert_eq!(
            form.baseline.custom_blacklist,
            vec!["com.a".to_owned(), "com.cli".to_owned()]
        );
        assert_eq!(
            form.draft.custom_blacklist,
            vec!["com.a".to_owned(), "com.b".to_owned(), "com.cli".to_owned()]
        );
        assert_eq!(
            form.draft.disabled_builtin_blacklist,
            vec!["music".to_owned(), "spotify".to_owned()]
        );
        assert_eq!(
            form.baseline.meeting_whitelist,
            vec!["com.meet.a".to_owned(), "com.meet.cli".to_owned()]
        );
        assert_eq!(
            form.draft.meeting_whitelist,
            vec!["com.meet.b".to_owned(), "com.meet.cli".to_owned()]
        );

        // Saving must emit ONLY the user's delta and NEVER revert the external CLI's additions.
        let delta = form
            .draft
            .build_save_delta(&form.baseline, Locale::En)
            .expect("valid delta");
        assert_eq!(delta.blacklist.added_apps, vec!["com.b".to_owned()]);
        assert!(delta.blacklist.removed_apps.is_empty());
        assert_eq!(delta.whitelist.added_apps, vec!["com.meet.b".to_owned()]);
        assert_eq!(delta.whitelist.removed_apps, vec!["com.meet.a".to_owned()]);
    }

    #[test]
    fn echo_tip_notifier_strictly_deduplicates_and_formats_en_zh_copy() {
        let mut notifier = EchoTipNotifierState::default();
        let startup = RuntimeStartupArgs::new(PathBuf::from("/tmp/heard-echo-tip-notifier-test"));
        let mut status = RuntimeStatusSnapshot::initial(&startup, &RecorderConfig::default(), true);

        let make_rec = |sid: &str, job_status: &str, echo: bool, notified: bool| {
            heard_recorder::outbox::UploadedSessionRecord {
                session_client_id: format!("client-{sid}"),
                server_url: "https://heard.example.com".to_owned(),
                session_id: sid.to_owned(),
                job_id: format!("job-{sid}"),
                source_app: "zoom".to_owned(),
                title_hint: Some("Weekly Sync".to_owned()),
                tags: Vec::new(),
                ended_at: None,
                uploaded_at: "2026-12-20T10:00:00Z".to_owned(),
                deduplicated: false,
                job_status: job_status.to_owned(),
                job_stage: Some(job_status.to_owned()),
                failed_stage: None,
                summary_title: Some("Q4 Roadmap Sync".to_owned()),
                summary_ready_notified: false,
                echo_detected: echo,
                echo_segments_removed: if echo { 6 } else { 0 },
                echo_bleed_ratio: if echo { 0.42 } else { 0.0 },
                echo_tip_notified: notified,
            }
        };

        // 1. In-progress job with echo_detected=true must wait until completed.
        status.recent_uploads = vec![make_rec("sess_running", "running", true, false)];
        assert_eq!(notifier.observe(&status), None);

        // 2. Failed job with echo_detected=true must not fire tip.
        status.recent_uploads = vec![make_rec("sess_failed", "failed", true, false)];
        assert_eq!(notifier.observe(&status), None);

        // 3. Completed clean session (echo_detected=false) must not fire tip.
        status.recent_uploads = vec![make_rec("sess_clean", "done", false, false)];
        assert_eq!(notifier.observe(&status), None);

        // 4. Completed echo session fires ONCE, then deduplicates across repeated ticks/polls.
        status.recent_uploads = vec![make_rec("sess_echo_1", "done", true, false)];
        let ev = notifier
            .observe(&status)
            .expect("must emit gentle echo headphone tip once when completed");
        assert_eq!(ev.session_id, "sess_echo_1");
        assert_eq!(ev.title, "Q4 Roadmap Sync");
        assert_eq!(ev.echo_segments_removed, 6);
        assert!((ev.echo_bleed_ratio - 0.42).abs() < 1e-6);
        assert!(notifier.has_notified("sess_echo_1"));

        // Repeated status ticks (even with changing duration/outbox fields) NEVER re-fire.
        for tick in 1..=5 {
            status.recording_duration_sec = tick as f64;
            status.outbox_pending = tick % 2;
            assert_eq!(
                notifier.observe(&status),
                None,
                "tick {tick} must not re-fire echo tip for already-notified session"
            );
        }

        // 5. Persisted echo_tip_notified=true prevents re-firing across app restarts.
        let mut restarted_notifier = EchoTipNotifierState::default();
        status.recent_uploads = vec![make_rec("sess_echo_1", "done", true, true)];
        assert_eq!(restarted_notifier.observe(&status), None);

        // 6. A new distinct completed echo session fires once and then deduplicates.
        status.recent_uploads.insert(0, make_rec("sess_echo_2", "done", true, false));
        let ev2 = notifier
            .observe(&status)
            .expect("distinct completed echo session should surface tip once");
        assert_eq!(ev2.session_id, "sess_echo_2");
        assert_eq!(notifier.observe(&status), None);

        // 7. Verify gentle EN and ZH tip copy + detail formatting.
        let en = Locale::En;
        let zh = Locale::ZhCn;
        assert!(en.t().echo_tip_title.contains("Headphone"));
        assert!(
            en.t().echo_tip_message.contains("speakerphone echo")
                && en.t().echo_tip_message.contains("headphones"),
            "unexpected EN copy: {}",
            en.t().echo_tip_message
        );
        assert!(zh.t().echo_tip_title.contains("耳机"));
        assert!(
            zh.t().echo_tip_message.contains("外放回声串轨")
                && zh.t().echo_tip_message.contains("佩戴耳机"),
            "unexpected ZH copy: {}",
            zh.t().echo_tip_message
        );

        let en_detail = en.fmt_echo_tip_detail(&ev.title, ev.echo_segments_removed, ev.echo_bleed_ratio);
        assert!(en_detail.contains("Q4 Roadmap Sync") && en_detail.contains("6") && en_detail.contains("42%"));
        let zh_detail = zh.fmt_echo_tip_detail(&ev.title, ev.echo_segments_removed, ev.echo_bleed_ratio);
        assert!(zh_detail.contains("Q4 Roadmap Sync") && zh_detail.contains("6") && zh_detail.contains("42%"));
    }

    fn sample_full_local_infer_node() -> LocalInferNodeStatus {
        LocalInferNodeStatus {
            configured: true,
            discovered: false,
            active: true,
            online: true,
            url: Some("http://192.168.5.20:8090".to_owned()),
            device: Some("metal".to_owned()),
            asr_backend: Some("mlx/vibevoice/VibeVoice-ASR-8bit".to_owned()),
            diarizer_backend: Some("mlx/native".to_owned()),
            aligner_backend: Some("mlx/Qwen3-ForcedAligner-0.6B-bf16".to_owned()),
            models_loaded: true,
            active_jobs: 1,
            queued_jobs: 0,
            max_queue_size: 1,
            queue_depth: 0,
            paused: false,
            paused_at: None,
            pause_reason: None,
            runtime: Some(LocalInferRuntimeParams {
                backend: "mlx".to_owned(),
                threads: 0,
                preload: false,
                idle_unload_sec: 180,
                max_upload_bytes: 512 * 1024 * 1024,
                upload_timeout_sec: 120,
                auto_download: true,
            }),
            last_checked_at: Some("2026-12-30T00:36:08Z".to_owned()),
            last_error: None,
            legacy_summary_only: false,
        }
    }

    #[test]
    fn local_infer_stage_parsers_distinguish_mlx_and_legacy_gguf_without_false_gguf_labels() {
        // Stage 1: ASR (MLX + CrispASR/GGUF)
        assert_eq!(
            parse_asr_model_short(Some("mlx/vibevoice/VibeVoice-ASR-8bit")),
            ("VibeVoice-ASR".to_owned(), Some("8-bit · MLX".to_owned()))
        );
        assert_eq!(
            parse_asr_model_short(Some("mlx/vibevoice/VibeVoice-ASR-4bit")),
            ("VibeVoice-ASR".to_owned(), Some("4-bit · MLX".to_owned()))
        );
        assert_eq!(
            parse_asr_model_short(Some("mlx/vibevoice/VibeVoice-ASR-bf16")),
            ("VibeVoice-ASR".to_owned(), Some("BF16 · MLX".to_owned()))
        );
        assert_eq!(
            parse_asr_model_short(Some("crispasr/vibevoice/vibevoice-asr-q8_0.gguf")),
            ("VibeVoice-ASR".to_owned(), Some("Q8_0 · GGUF".to_owned()))
        );
        assert_eq!(
            parse_asr_model_short(Some("qwen3-asr-1.7b-q8_0.gguf")),
            ("Qwen3-ASR 1.7B".to_owned(), Some("Q8_0 · GGUF".to_owned()))
        );

        // Stage 2: Diarizer (mlx/native, crispasr/native, legacy GGUF)
        assert_eq!(
            parse_diar_model_short(Some("mlx/native"), Locale::ZhCn),
            Some(("原生分离".to_owned(), Some("MLX".to_owned())))
        );
        assert_eq!(
            parse_diar_model_short(Some("mlx/native"), Locale::En),
            Some(("Native".to_owned(), Some("MLX".to_owned())))
        );
        assert_eq!(
            parse_diar_model_short(Some("crispasr/native"), Locale::ZhCn),
            Some(("原生分离".to_owned(), Some("CrispASR".to_owned())))
        );
        assert_eq!(
            parse_diar_model_short(Some("crispasr/native"), Locale::En),
            Some(("Native".to_owned(), Some("CrispASR".to_owned())))
        );
        assert_eq!(
            parse_diar_model_short(
                Some("transcribe.cpp/Nemotron-3-Diarization-BF16.gguf"),
                Locale::En
            ),
            Some(("Nemotron 3".to_owned(), Some("BF16 · GGUF".to_owned())))
        );

        // Stage 3: Aligner (MLX + CrispASR/GGUF + disabled None)
        assert_eq!(
            parse_aligner_model_short(Some("mlx/Qwen3-ForcedAligner-0.6B-bf16")),
            Some((
                "Qwen3-ForcedAligner 0.6B".to_owned(),
                Some("BF16 · MLX".to_owned())
            ))
        );
        assert_eq!(
            parse_aligner_model_short(Some("mlx/Qwen3-ForcedAligner-0.6B-4bit")),
            Some((
                "Qwen3-ForcedAligner 0.6B".to_owned(),
                Some("4-bit · MLX".to_owned())
            ))
        );
        assert_eq!(
            parse_aligner_model_short(Some("crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf")),
            Some((
                "Qwen3-ForcedAligner 0.6B".to_owned(),
                Some("Q4_K · GGUF".to_owned())
            ))
        );
        assert_eq!(parse_aligner_model_short(None), None);
    }

    #[test]
    fn local_infer_panel_renders_3_stage_mlx_ribbon_paused_controls_and_drawer_in_zh_and_en() {
        let cfg = RecorderConfig {
            server_url: Some("http://127.0.0.1:4327".to_owned()),
            ..Default::default()
        };
        let mut form = SettingsFormState::from_load_result(Ok(cfg));
        let mut status = sample_status();
        status.server_configured = true;
        status.server_url = Some("http://127.0.0.1:4327".to_owned());

        let mut panel = LocalInferPanelState::default();
        assert!(!panel.is_expanded(), "card starts in compact mode by default");
        assert!(panel.should_auto_poll(&form, &status));

        let ctx = ProbeContext::from_state(&form, &status);

        // State 1a: Online · Inferring (1 active, 0/1 queued) + 3-stage MLX ribbon.
        let seq = panel.begin_refresh(ctx.clone(), true).expect("begin refresh");
        assert!(!panel.should_auto_poll(&form, &status), "no overlapping polls");
        let node_inferring = sample_full_local_infer_node();
        assert!(panel.finish_refresh(
            seq,
            &ctx,
            &ServerOpsReport {
                normalized_url: Some("http://127.0.0.1:4327".to_owned()),
                outcome: ServerOpsOutcome::Available {
                    status: Box::new(ServerOpsStatus {
                        asr_configured: true,
                        asr_backend: "local_infer".to_owned(),
                        voiceprint_enabled: true,
                        local_infer: Some(node_inferring.clone()),
                    }),
                },
            }
        ));

        let compact_zh = panel.presentation(&form, &status, Locale::ZhCn);
        assert_eq!(compact_zh.mode, LocalInferVisualMode::OnlineInferring);
        assert_eq!(compact_zh.status_pill_text, "在线 · 推理中");
        assert_eq!(compact_zh.device_badge.as_deref(), Some("Metal"));
        assert_eq!(compact_zh.source_badge, Some("显式配置"));
        assert_eq!(
            compact_zh.slot_cells,
            vec![LocalInferSlotCell::Active, LocalInferSlotCell::Empty]
        );
        // Unload hidden while active_jobs == 1; Pause available.
        assert!(compact_zh.show_pause_resume && compact_zh.pause_resume_enabled);
        assert_eq!(compact_zh.pause_resume_label, "暂停推理");
        assert!(!compact_zh.show_unload);
        assert_eq!(compact_zh.stages.len(), 3);
        assert!(compact_zh.stages.iter().all(|s| s.state == LocalInferStageState::Loaded));
        assert_eq!(compact_zh.stages[0].head_title, "1 · ASR");
        assert_eq!(compact_zh.stages[0].model_label, "VibeVoice-ASR");
        assert_eq!(compact_zh.stages[0].sub_label.as_deref(), Some("8-bit · MLX"));
        assert_eq!(compact_zh.stages[1].head_title, "2 · 分离");
        assert_eq!(compact_zh.stages[1].model_label, "原生分离");
        assert_eq!(compact_zh.stages[1].sub_label.as_deref(), Some("MLX"));
        assert_eq!(compact_zh.stages[2].head_title, "3 · 词级对齐");
        assert_eq!(compact_zh.stages[2].model_label, "Qwen3-ForcedAligner 0.6B");
        assert_eq!(compact_zh.stages[2].sub_label.as_deref(), Some("BF16 · MLX"));
        for stage in &compact_zh.stages {
            assert!(
                !stage.sub_label.as_deref().unwrap_or("").contains("GGUF"),
                "MLX stage must never render GGUF: {stage:?}"
            );
        }
        assert!(compact_zh.drawer.is_none(), "compact mode hides drawer");

        // Expand drawer: verify MLX Metal auto-scheduling + 3-row Models view (no 11-param pipeline).
        panel.toggle_expanded();
        let expanded_zh = panel.presentation(&form, &status, Locale::ZhCn);
        let drawer_zh = expanded_zh.drawer.expect("expanded drawer");
        assert_eq!(drawer_zh.runtime.url, "http://192.168.5.20:8090");
        assert_eq!(drawer_zh.runtime.backend_to_device, "mlx → metal");
        assert!(drawer_zh.runtime.load_policy.contains("preload: false"));
        assert!(drawer_zh.runtime.idle_unload.contains("180 s"));
        assert_eq!(drawer_zh.runtime.threads, "Metal 自动调度");
        assert!(drawer_zh.runtime.concurrency.contains("1 执行 + 1 排队"));
        assert_eq!(drawer_zh.runtime.max_upload, "512 MiB");
        assert_eq!(drawer_zh.runtime.upload_timeout, "120 s");
        assert_eq!(drawer_zh.runtime.auto_download, "开启 (true)");
        assert!(drawer_zh.runtime.last_checked.contains("2026-12-30 00:36:08 UTC"));
        assert_eq!(drawer_zh.models.asr, "mlx/vibevoice/VibeVoice-ASR-8bit");
        assert_eq!(drawer_zh.models.diarizer, "mlx/native");
        assert_eq!(
            drawer_zh.models.aligner,
            "mlx/Qwen3-ForcedAligner-0.6B-bf16"
        );

        let expanded_en = panel.presentation(&form, &status, Locale::En);
        assert_eq!(
            expanded_en.drawer.as_ref().unwrap().runtime.threads,
            "Metal (auto)"
        );

        // State 1b: Idle & models_loaded=true -> Unload Model button shown & enabled; aligner disabled when None.
        let mut node_idle_loaded = node_inferring.clone();
        node_idle_loaded.active_jobs = 0;
        node_idle_loaded.aligner_backend = None;
        let seq_idle = panel.begin_refresh(ctx.clone(), false).unwrap();
        panel.finish_refresh(
            seq_idle,
            &ctx,
            &ServerOpsReport {
                normalized_url: Some("http://127.0.0.1:4327".to_owned()),
                outcome: ServerOpsOutcome::Available {
                    status: Box::new(ServerOpsStatus {
                        asr_configured: true,
                        asr_backend: "local_infer".to_owned(),
                        voiceprint_enabled: true,
                        local_infer: Some(node_idle_loaded),
                    }),
                },
            },
        );
        let loaded_zh = panel.presentation(&form, &status, Locale::ZhCn);
        assert_eq!(loaded_zh.mode, LocalInferVisualMode::OnlineLoaded);
        assert!(loaded_zh.show_unload && loaded_zh.unload_enabled);
        assert_eq!(loaded_zh.unload_label, "释放内存");
        assert_eq!(loaded_zh.stages[2].state, LocalInferStageState::Disabled);
        assert_eq!(loaded_zh.stages[2].head_badge, "未启用");
        assert_eq!(loaded_zh.drawer.as_ref().unwrap().models.aligner, "未启用");

        // Control transition: Unload -> models_loaded becomes false, Unload hides.
        let ctrl_seq = panel
            .begin_control(LocalInferControlAction::Unload, ctx.clone())
            .expect("begin unload");
        let unloading_en = panel.presentation(&form, &status, Locale::En);
        assert!(unloading_en.show_unload && !unloading_en.unload_enabled);
        assert_eq!(unloading_en.unload_label, "Unloading…");
        assert_eq!(
            panel.finish_control(
                ctrl_seq,
                &ctx,
                &LocalInferControlOutcome::Ok {
                    paused: None,
                    aborted_jobs: None,
                    woken_jobs: None,
                    unloaded: Some(true),
                    local_infer: None,
                },
            ),
            Some(LocalInferControlAction::Unload)
        );
        let after_unload_en = panel.presentation(&form, &status, Locale::En);
        assert_eq!(after_unload_en.mode, LocalInferVisualMode::OnlineSleeping);
        assert!(!after_unload_en.show_unload);

        // Control transition: Pause -> Paused visual mode (Warn pill, never error card, Resume shown).
        let mut paused_node = sample_full_local_infer_node();
        paused_node.active_jobs = 0;
        paused_node.models_loaded = false;
        paused_node.paused = true;
        paused_node.paused_at = Some("2026-12-30T01:00:00Z".to_owned());
        paused_node.pause_reason = Some("释放 Mac GPU".to_owned());
        let pause_seq = panel
            .begin_control(LocalInferControlAction::Pause, ctx.clone())
            .expect("begin pause");
        assert_eq!(
            panel.finish_control(
                pause_seq,
                &ctx,
                &LocalInferControlOutcome::Ok {
                    paused: Some(true),
                    aborted_jobs: Some(1),
                    woken_jobs: None,
                    unloaded: None,
                    local_infer: Some(Box::new(paused_node)),
                },
            ),
            Some(LocalInferControlAction::Pause)
        );
        let paused_zh = panel.presentation(&form, &status, Locale::ZhCn);
        assert_eq!(paused_zh.mode, LocalInferVisualMode::Paused);
        assert_eq!(paused_zh.pill_tone, LocalInferPillTone::Warn);
        assert_eq!(paused_zh.status_pill_text, "已暂停推理");
        assert!(!paused_zh.is_error_card, "paused card must never be an error card");
        assert!(paused_zh.show_pause_resume && paused_zh.is_paused);
        assert_eq!(paused_zh.pause_resume_label, "恢复推理");
        assert!(
            paused_zh
                .info_title
                .as_deref()
                .unwrap_or("")
                .contains("释放 Mac GPU")
        );
        assert!(
            paused_zh
                .info_hint
                .as_deref()
                .unwrap_or("")
                .contains("安全排队")
        );

        // State 1c: Saturated (1 active, 1/1 queued).
        let mut node_sat = node_inferring;
        node_sat.queued_jobs = 1;
        let seq_sat = panel.begin_refresh(ctx.clone(), false).unwrap();
        panel.finish_refresh(
            seq_sat,
            &ctx,
            &ServerOpsReport {
                normalized_url: Some("http://127.0.0.1:4327".to_owned()),
                outcome: ServerOpsOutcome::Available {
                    status: Box::new(ServerOpsStatus {
                        asr_configured: true,
                        asr_backend: "local_infer".to_owned(),
                        voiceprint_enabled: true,
                        local_infer: Some(node_sat),
                    }),
                },
            },
        );
        let sat_en = panel.presentation(&form, &status, Locale::En);
        assert_eq!(sat_en.mode, LocalInferVisualMode::OnlineSaturated);
        assert_eq!(sat_en.pill_tone, LocalInferPillTone::Warn);
        assert_eq!(sat_en.status_pill_text, "Busy · Queue Full");
        assert!(sat_en.slot_saturated);

        // State 2: Online · On-Demand Sleep (discovered loopback, models_loaded=false, 0 active).
        let mut node_sleep = sample_full_local_infer_node();
        node_sleep.configured = false;
        node_sleep.discovered = true;
        node_sleep.models_loaded = false;
        node_sleep.active_jobs = 0;
        let seq_sl = panel.begin_refresh(ctx.clone(), false).unwrap();
        panel.finish_refresh(
            seq_sl,
            &ctx,
            &ServerOpsReport {
                normalized_url: Some("http://127.0.0.1:4327".to_owned()),
                outcome: ServerOpsOutcome::Available {
                    status: Box::new(ServerOpsStatus {
                        asr_configured: true,
                        asr_backend: "local_infer".to_owned(),
                        voiceprint_enabled: true,
                        local_infer: Some(node_sleep),
                    }),
                },
            },
        );
        let sleep_zh = panel.presentation(&form, &status, Locale::ZhCn);
        assert_eq!(sleep_zh.mode, LocalInferVisualMode::OnlineSleeping);
        assert_eq!(sleep_zh.pill_tone, LocalInferPillTone::Sleep);
        assert_eq!(sleep_zh.source_badge, Some("本机自动发现"));
        assert_eq!(sleep_zh.stages.len(), 3);
        assert!(sleep_zh.stages.iter().all(|s| s.state == LocalInferStageState::Sleeping));

        // State 3: Offline / probe error with safe queue reassurance.
        let mut node_off = sample_full_local_infer_node();
        node_off.online = false;
        node_off.models_loaded = false;
        node_off.active_jobs = 0;
        node_off.last_error =
            Some("dial tcp 192.168.5.20:8090: connect: connection refused".to_owned());
        let seq_off = panel.begin_refresh(ctx.clone(), false).unwrap();
        panel.finish_refresh(
            seq_off,
            &ctx,
            &ServerOpsReport {
                normalized_url: Some("http://100.64.0.10:4327".to_owned()),
                outcome: ServerOpsOutcome::Available {
                    status: Box::new(ServerOpsStatus {
                        asr_configured: true,
                        asr_backend: "local_infer".to_owned(),
                        voiceprint_enabled: true,
                        local_infer: Some(node_off),
                    }),
                },
            },
        );
        let off_zh = panel.presentation(&form, &status, Locale::ZhCn);
        assert_eq!(off_zh.mode, LocalInferVisualMode::Offline);
        assert!(off_zh.is_error_card);
        assert_eq!(off_zh.refresh_button_label, "重试探测");
        assert!(
            off_zh
                .offline_error_detail
                .as_deref()
                .unwrap_or("")
                .contains("connection refused")
        );
        assert!(off_zh.offline_reassurance.unwrap_or("").contains("自动续转"));
        assert_eq!(off_zh.stages.len(), 3);
        assert!(off_zh.stages.iter().all(|s| s.state == LocalInferStageState::Offline));

        // State 4: Pure cloud mode (local_infer not active).
        let seq_cloud = panel.begin_refresh(ctx.clone(), false).unwrap();
        panel.finish_refresh(
            seq_cloud,
            &ctx,
            &ServerOpsReport {
                normalized_url: Some("http://127.0.0.1:4327".to_owned()),
                outcome: ServerOpsOutcome::Available {
                    status: Box::new(ServerOpsStatus {
                        asr_configured: true,
                        asr_backend: "openai_compat".to_owned(),
                        voiceprint_enabled: false,
                        local_infer: None,
                    }),
                },
            },
        );
        let cloud_en = panel.presentation(&form, &status, Locale::En);
        assert_eq!(cloud_en.mode, LocalInferVisualMode::CloudOnly);
        assert_eq!(
            cloud_en.cloud_asr_badge.as_deref(),
            Some("Current ASR: openai_compat (Cloud)")
        );
        assert!(!cloud_en.can_expand);
        assert!(!cloud_en.show_pause_resume);
        assert!(!cloud_en.show_unload);

        // Legacy capabilities without nested `local_infer` object shows basic status + upgrade hint.
        let legacy_caps = heard_recorder::uploader::ServerCapabilities {
            version: "0.1.3".to_owned(),
            max_upload_bytes: 536_870_912,
            timezone: "Asia/Shanghai".to_owned(),
            asr_configured: true,
            asr_backend: "local_infer".to_owned(),
            local_infer_active: true,
            local_infer_online: true,
            local_infer: None,
            llm_configured: false,
            correction_enabled: false,
            embedding_configured: false,
            voiceprint_enabled: true,
        };
        let legacy_ops = legacy_caps.to_ops_status();
        assert!(legacy_ops.local_infer.as_ref().unwrap().legacy_summary_only);
        let seq_legacy = panel.begin_refresh(ctx.clone(), false).unwrap();
        panel.finish_refresh(
            seq_legacy,
            &ctx,
            &ServerOpsReport {
                normalized_url: Some("http://127.0.0.1:4327".to_owned()),
                outcome: ServerOpsOutcome::Available {
                    status: Box::new(legacy_ops),
                },
            },
        );
        let legacy_zh = panel.presentation(&form, &status, Locale::ZhCn);
        assert_eq!(legacy_zh.mode, LocalInferVisualMode::LegacyServer);
        assert_eq!(legacy_zh.pill_tone, LocalInferPillTone::Ok);
        assert!(legacy_zh.stages.is_empty());
        assert!(!legacy_zh.can_expand);
        assert!(!legacy_zh.show_pause_resume);
        assert!(legacy_zh.drawer.is_none());

        // Editing Server URL invalidates displayed snapshot and pauses auto-polling.
        form.edit_server_url("https://new.example.com".to_owned());
        let next_ctx = ProbeContext::from_state(&form, &status);
        assert!(panel.reconcile_context(&next_ctx));
        assert!(!panel.should_auto_poll(&form, &status));
        assert_eq!(
            panel.presentation(&form, &status, Locale::ZhCn).mode,
            LocalInferVisualMode::UnsavedCredentials
        );
    }
}
