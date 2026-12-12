use crate::detect::AudioProcessSnapshot;
use crate::detect::rules::BlacklistConfig;
use std::fmt;
use std::time::{Duration, Instant};

pub const HNS_PER_SECOND: u64 = 10_000_000;
pub const HNS_PER_MILLIS: u64 = 10_000;

pub const DEFAULT_PROCESS_SILENCE_THRESHOLD: Duration = Duration::from_secs(3);
pub const DEFAULT_EXTREME_CONFLICT_THRESHOLD: Duration = Duration::from_secs(5);
pub const DEFAULT_SILENCE_RMS_THRESHOLD: f32 = 0.001; // -60 dBFS
pub const DEFAULT_MIC_ACTIVE_PEAK: f32 = 0.01;
pub const DEFAULT_MIC_ACTIVE_RMS: f32 = 0.003;
pub const DEFAULT_MIC_ACTIVITY_GRACE: Duration = Duration::from_millis(500);
pub const DEFAULT_RENDER_ENDPOINT_PEAK_THRESHOLD: f32 = 0.01;

pub const DEFAULT_QPC_JITTER_TOLERANCE_MS: u32 = 20;
/// Strictly below `AudioMixer`'s `DEFAULT_MAX_SKEW_MS` (100 ms) so sub-skew packet jitter is
/// absorbed locally while >100 ms single-track stalls and >500 ms wall-clock gaps remain owned
/// exclusively by `AudioMixer` (preventing double zero-padding and ring buffer overflows).
pub const DEFAULT_QPC_MAX_PAD_GAP_MS: u32 = 80;

pub const EXTREME_CONFLICT_WARNING_GUIDANCE: &str = "Both Windows Process Loopback and Device Loopback produced silence while a meeting/microphone was active (likely AudioCategory_Communications stream combined with Bluetooth HFP Bypass). Switch to the web meeting client (Chrome/Edge) or use a wired/USB headset to capture remote audio.";

const COMMUNICATIONS_COMPAT_EXES: &[&str] = &[
    "ms-teams.exe",
    "ms-teams_modulehost.exe",
    "teams.exe",
    "whatsapp.exe",
    "whatsapp.root.exe",
    "8x8 work.exe",
    "8x8work.exe",
];

const COMMUNICATIONS_COMPAT_PACKAGE_PREFIXES: &[&str] =
    &["msteams_", "5319275a.whatsappdesktop_"];

pub fn extract_process_basename(raw: &str) -> &str {
    raw.trim()
        .rsplit(['\\', '/'])
        .next()
        .unwrap_or("")
        .trim()
}

pub fn requires_device_loopback(process_identifier: &str) -> bool {
    let base = extract_process_basename(process_identifier);
    if base.is_empty() {
        return false;
    }
    if COMMUNICATIONS_COMPAT_EXES
        .iter()
        .any(|&exe| base.eq_ignore_ascii_case(exe))
    {
        return true;
    }
    COMMUNICATIONS_COMPAT_PACKAGE_PREFIXES
        .iter()
        .any(|&prefix| {
            base.len() >= prefix.len()
                && base.as_bytes()[..prefix.len()].eq_ignore_ascii_case(prefix.as_bytes())
        })
}

/// Selects the target PID passed to `PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE`.
///
/// WASAPI Process Loopback accepts a single `TargetProcessId` per stream. Because `heard-recorder`
/// renders no audio during Process Loopback, if a blacklisted entertainment process (e.g.
/// `Spotify.exe`, `QQMusic.exe`) is actively rendering output, we exclude that process tree's root
/// PID; otherwise we exclude `self_pid`.
pub fn select_process_loopback_excluded_pid(
    snapshots: &[AudioProcessSnapshot],
    blacklist: &BlacklistConfig,
    self_pid: u32,
) -> u32 {
    snapshots
        .iter()
        .find(|snap| !snap.is_self && snap.is_running_output && blacklist.is_snapshot_blacklisted(snap))
        .and_then(|snap| {
            let root = snap.attributed.pid;
            if root > 0 {
                Some(root as u32)
            } else if snap.pid > 0 {
                Some(snap.pid as u32)
            } else {
                None
            }
        })
        .unwrap_or(self_pid)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WindowsLoopbackMode {
    ProcessLoopback,
    DeviceLoopback,
}

impl fmt::Display for WindowsLoopbackMode {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::ProcessLoopback => f.write_str("process_loopback"),
            Self::DeviceLoopback => f.write_str("device_loopback"),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FallbackReason {
    CommunicationsCompatibilityList,
    ProcessLoopbackSilentWhileActive,
}

impl fmt::Display for FallbackReason {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::CommunicationsCompatibilityList => {
                f.write_str("communications_compatibility_list")
            }
            Self::ProcessLoopbackSilentWhileActive => {
                f.write_str("process_loopback_silent_while_active")
            }
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FallbackDecision {
    Stay,
    SwitchToDeviceLoopback { reason: FallbackReason },
    ExtremeConflictAlert { silent_duration: Duration },
}

#[derive(Debug, Clone, Copy)]
pub struct FallbackConfig {
    pub process_silence_threshold: Duration,
    pub extreme_conflict_threshold: Duration,
    pub silence_rms_threshold: f32,
    pub mic_active_peak_threshold: f32,
    pub mic_active_rms_threshold: f32,
    pub mic_activity_grace: Duration,
    pub render_endpoint_peak_threshold: f32,
}

impl Default for FallbackConfig {
    fn default() -> Self {
        Self {
            process_silence_threshold: DEFAULT_PROCESS_SILENCE_THRESHOLD,
            extreme_conflict_threshold: DEFAULT_EXTREME_CONFLICT_THRESHOLD,
            silence_rms_threshold: DEFAULT_SILENCE_RMS_THRESHOLD,
            mic_active_peak_threshold: DEFAULT_MIC_ACTIVE_PEAK,
            mic_active_rms_threshold: DEFAULT_MIC_ACTIVE_RMS,
            mic_activity_grace: DEFAULT_MIC_ACTIVITY_GRACE,
            render_endpoint_peak_threshold: DEFAULT_RENDER_ENDPOINT_PEAK_THRESHOLD,
        }
    }
}

#[derive(Debug, Clone, Copy)]
pub struct FallbackObservation {
    pub now: Instant,
    pub loopback_rms: f32,
    pub mic_peak: f32,
    pub mic_rms: f32,
    pub meeting_render_session_active: bool,
    pub communications_app_active: bool,
    pub blacklisted_output_active: bool,
    pub render_endpoint_peak: f32,
}

#[derive(Debug, Clone, Copy)]
pub struct WindowsLoopbackFallbackMachine {
    config: FallbackConfig,
    mode: WindowsLoopbackMode,
    proven_audible_in_process_mode: bool,
    last_mic_active_at: Option<Instant>,
    process_silent_since: Option<Instant>,
    device_silent_since: Option<Instant>,
    switch_requested: bool,
    extreme_conflict_alerted: bool,
    fallback_count: u64,
    extreme_conflict_count: u64,
}

impl WindowsLoopbackFallbackMachine {
    pub fn new(config: FallbackConfig, initial_mode: WindowsLoopbackMode) -> Self {
        Self {
            config,
            mode: initial_mode,
            proven_audible_in_process_mode: false,
            last_mic_active_at: None,
            process_silent_since: None,
            device_silent_since: None,
            switch_requested: false,
            extreme_conflict_alerted: false,
            fallback_count: 0,
            extreme_conflict_count: 0,
        }
    }

    #[inline]
    pub fn mode(&self) -> WindowsLoopbackMode {
        self.mode
    }

    #[inline]
    pub fn fallback_count(&self) -> u64 {
        self.fallback_count
    }

    #[inline]
    pub fn extreme_conflict_count(&self) -> u64 {
        self.extreme_conflict_count
    }

    #[inline]
    pub fn is_extreme_conflict_active(&self) -> bool {
        self.extreme_conflict_alerted
    }

    #[inline]
    pub fn is_process_mode_proven_audible(&self) -> bool {
        self.proven_audible_in_process_mode
    }

    #[inline]
    pub fn observe(&mut self, obs: FallbackObservation) -> FallbackDecision {
        let audible = obs.loopback_rms.is_finite()
            && obs.loopback_rms >= self.config.silence_rms_threshold;

        let mic_active_now = (obs.mic_peak.is_finite()
            && obs.mic_peak >= self.config.mic_active_peak_threshold)
            || (obs.mic_rms.is_finite()
                && obs.mic_rms >= self.config.mic_active_rms_threshold);

        if mic_active_now {
            self.last_mic_active_at = Some(obs.now);
        }

        let mic_active = self.last_mic_active_at.is_some_and(|at| {
            obs.now.saturating_duration_since(at) <= self.config.mic_activity_grace
        });

        // Suppress global render endpoint peak when a blacklisted entertainment process is rendering,
        // so excluded background music (e.g. Spotify) cannot falsely trigger a Device Loopback downgrade.
        let endpoint_meter_active = !obs.blacklisted_output_active
            && obs.render_endpoint_peak.is_finite()
            && obs.render_endpoint_peak >= self.config.render_endpoint_peak_threshold;

        match self.mode {
            WindowsLoopbackMode::ProcessLoopback => {
                // Static AudioCategory_Communications compatibility list always takes priority
                // (e.g. Teams ringtone is audible on AudioCategory_Other, then call audio goes silent).
                if obs.communications_app_active {
                    if !self.switch_requested {
                        self.switch_requested = true;
                        return FallbackDecision::SwitchToDeviceLoopback {
                            reason: FallbackReason::CommunicationsCompatibilityList,
                        };
                    }
                    return FallbackDecision::Stay;
                }

                if audible {
                    self.proven_audible_in_process_mode = true;
                    self.process_silent_since = None;
                    return FallbackDecision::Stay;
                }

                // Once Process Loopback has delivered real audible remote speech in this session,
                // normal conversational pauses or local monologues must never downgrade it.
                if self.proven_audible_in_process_mode {
                    self.process_silent_since = None;
                    return FallbackDecision::Stay;
                }

                // Only remote-output signals (never local mic monologue alone) indicate that
                // Process Loopback should be hearing audio.
                let remote_activity_expected =
                    obs.meeting_render_session_active || endpoint_meter_active;
                if !remote_activity_expected {
                    self.process_silent_since = None;
                    return FallbackDecision::Stay;
                }

                let since = *self.process_silent_since.get_or_insert(obs.now);
                if obs.now.saturating_duration_since(since)
                    >= self.config.process_silence_threshold
                    && !self.switch_requested
                {
                    self.switch_requested = true;
                    return FallbackDecision::SwitchToDeviceLoopback {
                        reason: FallbackReason::ProcessLoopbackSilentWhileActive,
                    };
                }

                FallbackDecision::Stay
            }
            WindowsLoopbackMode::DeviceLoopback => {
                if audible {
                    self.device_silent_since = None;
                    self.extreme_conflict_alerted = false;
                    return FallbackDecision::Stay;
                }

                let conflict_activity_expected = obs.meeting_render_session_active
                    || obs.communications_app_active
                    || endpoint_meter_active
                    || (mic_active && self.fallback_count > 0);
                if !conflict_activity_expected {
                    self.device_silent_since = None;
                    return FallbackDecision::Stay;
                }

                let since = *self.device_silent_since.get_or_insert(obs.now);
                let silent_duration = obs.now.saturating_duration_since(since);
                if silent_duration >= self.config.extreme_conflict_threshold
                    && !self.extreme_conflict_alerted
                {
                    self.extreme_conflict_alerted = true;
                    self.extreme_conflict_count = self.extreme_conflict_count.saturating_add(1);
                    return FallbackDecision::ExtremeConflictAlert { silent_duration };
                }

                FallbackDecision::Stay
            }
        }
    }

    pub fn notify_mode_switched(&mut self, new_mode: WindowsLoopbackMode) {
        if self.mode == WindowsLoopbackMode::ProcessLoopback
            && new_mode == WindowsLoopbackMode::DeviceLoopback
        {
            self.fallback_count = self.fallback_count.saturating_add(1);
        }
        self.mode = new_mode;
        if new_mode == WindowsLoopbackMode::ProcessLoopback {
            self.proven_audible_in_process_mode = false;
        }
        self.process_silent_since = None;
        self.device_silent_since = None;
        self.switch_requested = false;
        self.extreme_conflict_alerted = false;
    }

    pub fn notify_switch_failed(&mut self) {
        self.switch_requested = false;
    }

    pub fn reset_for_recording(&mut self) {
        self.proven_audible_in_process_mode = false;
        self.last_mic_active_at = None;
        self.process_silent_since = None;
        self.device_silent_since = None;
        self.switch_requested = false;
        self.extreme_conflict_alerted = false;
    }

    pub fn reset_to_process_loopback(&mut self) {
        self.mode = WindowsLoopbackMode::ProcessLoopback;
        self.reset_for_recording();
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum QpcReanchorReason {
    InvalidTimestamp,
    TimestampError,
    NonMonotonicTimestamp,
    LargeGap { gap_ms: u64 },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum QpcAlignAction {
    Aligned,
    PadSilence { frames: usize, gap_ms: u64 },
    Reanchored { reason: QpcReanchorReason },
}

#[derive(Debug, Clone, Copy)]
pub struct QpcTimelineAligner {
    sample_rate_hz: u32,
    jitter_tolerance_ms: u32,
    max_pad_gap_ms: u32,
    anchored: bool,
    last_qpc_hns: u64,
    cumulative_hns_since_anchor: u128,
    emitted_frames_since_anchor: u64,
    total_padded_frames: u64,
    reanchor_count: u64,
}

impl QpcTimelineAligner {
    pub fn new(sample_rate_hz: u32) -> Self {
        Self::with_thresholds(
            sample_rate_hz,
            DEFAULT_QPC_JITTER_TOLERANCE_MS,
            DEFAULT_QPC_MAX_PAD_GAP_MS,
        )
    }

    pub fn with_thresholds(
        sample_rate_hz: u32,
        jitter_tolerance_ms: u32,
        max_pad_gap_ms: u32,
    ) -> Self {
        Self {
            sample_rate_hz: sample_rate_hz.max(1),
            jitter_tolerance_ms,
            max_pad_gap_ms: max_pad_gap_ms.max(jitter_tolerance_ms),
            anchored: false,
            last_qpc_hns: 0,
            cumulative_hns_since_anchor: 0,
            emitted_frames_since_anchor: 0,
            total_padded_frames: 0,
            reanchor_count: 0,
        }
    }

    #[inline]
    pub fn total_padded_frames(&self) -> u64 {
        self.total_padded_frames
    }

    #[inline]
    pub fn reanchor_count(&self) -> u64 {
        self.reanchor_count
    }

    #[inline]
    pub fn emitted_frames_since_anchor(&self) -> u64 {
        self.emitted_frames_since_anchor
    }

    pub fn reset(&mut self) {
        self.anchored = false;
        self.last_qpc_hns = 0;
        self.cumulative_hns_since_anchor = 0;
        self.emitted_frames_since_anchor = 0;
    }

    #[inline]
    pub fn align_packet(&mut self, qpc_hns: u64, packet_frames: u32) -> QpcAlignAction {
        self.align_packet_checked(qpc_hns, packet_frames, false)
    }

    #[inline]
    pub fn align_packet_checked(
        &mut self,
        qpc_hns: u64,
        packet_frames: u32,
        timestamp_error: bool,
    ) -> QpcAlignAction {
        if packet_frames == 0 {
            return QpcAlignAction::Aligned;
        }

        if timestamp_error {
            self.reset();
            self.reanchor_count = self.reanchor_count.saturating_add(1);
            return QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::TimestampError,
            };
        }

        if qpc_hns == 0 {
            self.reset();
            self.reanchor_count = self.reanchor_count.saturating_add(1);
            return QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::InvalidTimestamp,
            };
        }

        if !self.anchored {
            self.anchored = true;
            self.last_qpc_hns = qpc_hns;
            self.cumulative_hns_since_anchor = 0;
            self.emitted_frames_since_anchor = u64::from(packet_frames);
            return QpcAlignAction::Aligned;
        }

        let delta_hns = qpc_hns.wrapping_sub(self.last_qpc_hns);
        if delta_hns > (u64::MAX / 2) {
            self.reanchor_at(qpc_hns, packet_frames);
            return QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::NonMonotonicTimestamp,
            };
        }

        let max_pad_hns = u64::from(self.max_pad_gap_ms).saturating_mul(HNS_PER_MILLIS);
        if delta_hns > max_pad_hns {
            let gap_ms = delta_hns / HNS_PER_MILLIS;
            self.reanchor_at(qpc_hns, packet_frames);
            return QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::LargeGap { gap_ms },
            };
        }

        self.last_qpc_hns = qpc_hns;
        self.cumulative_hns_since_anchor = self
            .cumulative_hns_since_anchor
            .saturating_add(u128::from(delta_hns));

        let rate = u128::from(self.sample_rate_hz);
        let expected_at_start = ((self.cumulative_hns_since_anchor.saturating_mul(rate))
            .saturating_add(u128::from(HNS_PER_SECOND / 2)))
            / u128::from(HNS_PER_SECOND);
        let emitted = u128::from(self.emitted_frames_since_anchor);

        if expected_at_start > emitted {
            let lag_frames = expected_at_start - emitted;
            let jitter_frames = (u128::from(self.jitter_tolerance_ms) * rate) / 1000;
            let max_pad_frames = (u128::from(self.max_pad_gap_ms) * rate) / 1000;

            if lag_frames > max_pad_frames {
                let gap_ms = ((lag_frames * 1000) / rate) as u64;
                self.reanchor_at(qpc_hns, packet_frames);
                return QpcAlignAction::Reanchored {
                    reason: QpcReanchorReason::LargeGap { gap_ms },
                };
            }

            if lag_frames > jitter_frames {
                let frames = usize::try_from(lag_frames).unwrap_or(usize::MAX);
                let gap_ms = ((lag_frames * 1000) / rate) as u64;
                self.total_padded_frames = self.total_padded_frames.saturating_add(frames as u64);
                self.emitted_frames_since_anchor = self
                    .emitted_frames_since_anchor
                    .saturating_add(frames as u64)
                    .saturating_add(u64::from(packet_frames));
                return QpcAlignAction::PadSilence { frames, gap_ms };
            }
        }

        self.emitted_frames_since_anchor = self
            .emitted_frames_since_anchor
            .saturating_add(u64::from(packet_frames));
        QpcAlignAction::Aligned
    }

    #[inline]
    fn reanchor_at(&mut self, qpc_hns: u64, packet_frames: u32) {
        self.anchored = true;
        self.last_qpc_hns = qpc_hns;
        self.cumulative_hns_since_anchor = 0;
        self.emitted_frames_since_anchor = u64::from(packet_frames);
        self.reanchor_count = self.reanchor_count.saturating_add(1);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn obs_at(
        now: Instant,
        loopback_rms: f32,
        mic_peak: f32,
        meeting_render_session_active: bool,
        communications_app_active: bool,
    ) -> FallbackObservation {
        FallbackObservation {
            now,
            loopback_rms,
            mic_peak,
            mic_rms: mic_peak * 0.5,
            meeting_render_session_active,
            communications_app_active,
            blacklisted_output_active: false,
            render_endpoint_peak: 0.0,
        }
    }

    #[test]
    fn communications_compatibility_list_identifies_known_apps_case_insensitively() {
        assert!(requires_device_loopback("ms-teams.exe"));
        assert!(requires_device_loopback("MS-TEAMS.EXE"));
        assert!(requires_device_loopback(
            r"C:\Program Files\WindowsApps\MSTeams_24277\ms-teams.exe"
        ));
        assert!(requires_device_loopback("ms-teams_modulehost.exe"));
        assert!(requires_device_loopback("Teams.exe"));
        assert!(requires_device_loopback("WhatsApp.exe"));
        assert!(requires_device_loopback("8x8 Work.exe"));
        assert!(requires_device_loopback("MSTeams_8wekyb3d8bbwe"));
        assert!(requires_device_loopback(
            "5319275A.WhatsAppDesktop_cv1g1gvanyjgm"
        ));

        assert!(!requires_device_loopback("Zoom.exe"));
        assert!(!requires_device_loopback("Feishu.exe"));
        assert!(!requires_device_loopback("wemeetapp.exe"));
        assert!(!requires_device_loopback("chrome.exe"));
        assert!(!requires_device_loopback(""));
    }

    #[test]
    fn static_communications_app_immediately_switches_to_device_loopback() {
        let t0 = Instant::now();
        let mut sm = WindowsLoopbackFallbackMachine::new(
            FallbackConfig::default(),
            WindowsLoopbackMode::ProcessLoopback,
        );

        let decision = sm.observe(obs_at(t0, 0.0, 0.0, true, true));
        assert_eq!(
            decision,
            FallbackDecision::SwitchToDeviceLoopback {
                reason: FallbackReason::CommunicationsCompatibilityList,
            }
        );

        assert_eq!(
            sm.observe(obs_at(t0 + Duration::from_millis(100), 0.0, 0.0, true, true)),
            FallbackDecision::Stay
        );

        sm.notify_mode_switched(WindowsLoopbackMode::DeviceLoopback);
        assert_eq!(sm.mode(), WindowsLoopbackMode::DeviceLoopback);
        assert_eq!(sm.fallback_count(), 1);
    }

    #[test]
    fn process_loopback_auto_falls_back_when_unproven_and_meeting_render_session_silent() {
        let t0 = Instant::now();
        let mut sm = WindowsLoopbackFallbackMachine::new(
            FallbackConfig::default(),
            WindowsLoopbackMode::ProcessLoopback,
        );

        // Idle silence without active meeting render session must not trigger fallback.
        for sec in 0..10 {
            assert_eq!(
                sm.observe(obs_at(t0 + Duration::from_secs(sec), 0.0, 0.0005, false, false)),
                FallbackDecision::Stay
            );
        }

        // Active meeting render session (even with render_endpoint_peak == 0.0 due to Win11 BT HFP)
        // + Process Loopback silence (< -60 dBFS) for 3 seconds triggers Device Loopback fallback.
        let active_start = t0 + Duration::from_secs(11);
        assert_eq!(
            sm.observe(obs_at(active_start, 0.0001, 0.0, true, false)),
            FallbackDecision::Stay
        );
        assert_eq!(
            sm.observe(obs_at(
                active_start + Duration::from_millis(2_900),
                0.0002,
                0.0,
                true,
                false,
            )),
            FallbackDecision::Stay
        );
        assert_eq!(
            sm.observe(obs_at(
                active_start + Duration::from_secs(3),
                0.0002,
                0.0,
                true,
                false,
            )),
            FallbackDecision::SwitchToDeviceLoopback {
                reason: FallbackReason::ProcessLoopbackSilentWhileActive,
            }
        );
    }

    #[test]
    fn local_monologue_blacklisted_music_and_pauses_after_audible_audio_never_falsely_downgrade() {
        let t0 = Instant::now();
        let mut sm = WindowsLoopbackFallbackMachine::new(
            FallbackConfig::default(),
            WindowsLoopbackMode::ProcessLoopback,
        );

        // Regression #3a: 10s local user monologue without remote activity must NOT downgrade.
        for sec in 0..10 {
            assert_eq!(
                sm.observe(obs_at(t0 + Duration::from_secs(sec), 0.0, 0.25, false, false)),
                FallbackDecision::Stay
            );
        }

        // Regression #3b: Blacklisted entertainment app (Spotify) raising global endpoint peak
        // while Process Loopback correctly excludes it must NOT trigger a downgrade.
        for sec in 11..20 {
            let obs = FallbackObservation {
                now: t0 + Duration::from_secs(sec),
                loopback_rms: 0.0,
                mic_peak: 0.0,
                mic_rms: 0.0,
                meeting_render_session_active: false,
                communications_app_active: false,
                blacklisted_output_active: true,
                render_endpoint_peak: 0.45,
            };
            assert_eq!(sm.observe(obs), FallbackDecision::Stay);
        }

        // Regression #3c: Once Process Loopback delivers real audible audio (>= -60 dBFS),
        // it is proven non-Communications; subsequent 10s conversational pauses must NOT downgrade.
        let t_audio = t0 + Duration::from_secs(21);
        assert_eq!(
            sm.observe(obs_at(t_audio, 0.04, 0.0, true, false)),
            FallbackDecision::Stay
        );
        assert!(sm.is_process_mode_proven_audible());

        for sec in 22..35 {
            assert_eq!(
                sm.observe(obs_at(t0 + Duration::from_secs(sec), 0.0, 0.15, true, false)),
                FallbackDecision::Stay
            );
        }
        assert_eq!(sm.mode(), WindowsLoopbackMode::ProcessLoopback);

        // Even after proven audible (e.g. Teams ringtone on AudioCategory_Other), explicit
        // static AudioCategory_Communications app hit still switches immediately.
        assert_eq!(
            sm.observe(obs_at(t0 + Duration::from_secs(36), 0.0, 0.0, true, true)),
            FallbackDecision::SwitchToDeviceLoopback {
                reason: FallbackReason::CommunicationsCompatibilityList,
            }
        );
    }

    #[test]
    fn five_second_extreme_conflict_alert_fires_once_and_rearms_after_recovery() {
        let t0 = Instant::now();
        let mut sm = WindowsLoopbackFallbackMachine::new(
            FallbackConfig::default(),
            WindowsLoopbackMode::ProcessLoopback,
        );

        assert_eq!(
            sm.observe(obs_at(t0, 0.0, 0.1, true, true)),
            FallbackDecision::SwitchToDeviceLoopback {
                reason: FallbackReason::CommunicationsCompatibilityList,
            }
        );
        sm.notify_mode_switched(WindowsLoopbackMode::DeviceLoopback);

        let dev_start = t0 + Duration::from_millis(100);
        assert_eq!(
            sm.observe(obs_at(dev_start, 0.0, 0.1, true, true)),
            FallbackDecision::Stay
        );
        assert_eq!(
            sm.observe(obs_at(
                dev_start + Duration::from_millis(4_900),
                0.0,
                0.1,
                true,
                true,
            )),
            FallbackDecision::Stay
        );

        assert_eq!(
            sm.observe(obs_at(
                dev_start + Duration::from_secs(5),
                0.0,
                0.1,
                true,
                true,
            )),
            FallbackDecision::ExtremeConflictAlert {
                silent_duration: Duration::from_secs(5),
            }
        );
        assert!(sm.is_extreme_conflict_active());
        assert_eq!(sm.extreme_conflict_count(), 1);

        assert_eq!(
            sm.observe(obs_at(
                dev_start + Duration::from_secs(8),
                0.0,
                0.1,
                true,
                true,
            )),
            FallbackDecision::Stay
        );

        assert_eq!(
            sm.observe(obs_at(
                dev_start + Duration::from_secs(9),
                0.06,
                0.1,
                true,
                true,
            )),
            FallbackDecision::Stay
        );
        assert!(!sm.is_extreme_conflict_active());

        let silent_again = dev_start + Duration::from_secs(10);
        assert_eq!(
            sm.observe(obs_at(silent_again, 0.0, 0.1, true, true)),
            FallbackDecision::Stay
        );
        assert_eq!(
            sm.observe(obs_at(
                silent_again + Duration::from_secs(5),
                0.0,
                0.1,
                true,
                true,
            )),
            FallbackDecision::ExtremeConflictAlert {
                silent_duration: Duration::from_secs(5),
            }
        );
        assert_eq!(sm.extreme_conflict_count(), 2);
    }

    #[test]
    fn qpc_aligner_keeps_steady_10ms_packets_aligned_and_absorbs_small_jitter() {
        let mut aligner = QpcTimelineAligner::new(48_000);
        let base_qpc = 500_000_000_000u64;

        for i in 0..100u64 {
            let qpc = base_qpc + i * 100_000;
            assert_eq!(aligner.align_packet(qpc, 480), QpcAlignAction::Aligned);
        }
        assert_eq!(aligner.emitted_frames_since_anchor(), 48_000);
        assert_eq!(aligner.total_padded_frames(), 0);
        assert_eq!(aligner.reanchor_count(), 0);

        let jittered_qpc = base_qpc + 100 * 100_000 + 150_000;
        assert_eq!(
            aligner.align_packet(jittered_qpc, 480),
            QpcAlignAction::Aligned
        );
        assert_eq!(aligner.total_padded_frames(), 0);
    }

    #[test]
    fn qpc_aligner_pads_sub_skew_gap_and_reanchors_above_80ms_to_avoid_mixer_double_padding() {
        let mut aligner = QpcTimelineAligner::new(48_000);
        let t0 = 1_000_000_000u64;

        assert_eq!(aligner.align_packet(t0, 480), QpcAlignAction::Aligned);
        // Sub-skew 50ms dropout (packet arrives at t0 + 60ms = 600_000 HNS):
        // Lag = 50ms = 2,400 frames @ 48 kHz (strictly < AudioMixer's 100ms skew threshold).
        assert_eq!(
            aligner.align_packet(t0 + 600_000, 480),
            QpcAlignAction::PadSilence {
                frames: 2_400,
                gap_ms: 50,
            }
        );
        assert_eq!(aligner.total_padded_frames(), 2_400);
        assert_eq!(aligner.emitted_frames_since_anchor(), 480 + 2_400 + 480);

        // Following packet 10ms later is immediately aligned again.
        assert_eq!(
            aligner.align_packet(t0 + 700_000, 480),
            QpcAlignAction::Aligned
        );

        // > 80ms gap (e.g. 250ms stall already zero-filled in real time by AudioMixer) MUST
        // re-anchor instead of padding a duplicate burst into the ring buffer.
        assert_eq!(
            aligner.align_packet(t0 + 3_200_000, 480),
            QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::LargeGap { gap_ms: 250 },
            }
        );
        assert_eq!(aligner.total_padded_frames(), 2_400);
    }

    #[test]
    fn qpc_aligner_handles_timestamp_error_zero_non_monotonic_and_u64_wrap() {
        let mut aligner = QpcTimelineAligner::new(48_000);

        // AUDCLNT_BUFFERFLAGS_TIMESTAMP_ERROR re-anchors without bogus padding even if qpc jumps.
        assert_eq!(
            aligner.align_packet_checked(1_000_000_000, 480, false),
            QpcAlignAction::Aligned
        );
        assert_eq!(
            aligner.align_packet_checked(1_000_600_000, 480, true),
            QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::TimestampError,
            }
        );
        assert_eq!(aligner.total_padded_frames(), 0);

        // Invalid zero QPC timestamp re-anchors cleanly.
        assert_eq!(
            aligner.align_packet(0, 480),
            QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::InvalidTimestamp,
            }
        );

        // Anchor near u64::MAX and verify seamless wrap-around past 0.
        let near_max = u64::MAX - 50_000;
        assert_eq!(aligner.align_packet(near_max, 480), QpcAlignAction::Aligned);
        let wrapped = near_max.wrapping_add(100_000);
        assert!(wrapped < 100_000);
        assert_eq!(aligner.align_packet(wrapped, 480), QpcAlignAction::Aligned);

        // 50ms gap across wrap pads exact 2,400 frames.
        let wrapped_gap = wrapped.wrapping_add(600_000);
        assert_eq!(
            aligner.align_packet(wrapped_gap, 480),
            QpcAlignAction::PadSilence {
                frames: 2_400,
                gap_ms: 50,
            }
        );

        // Backward (non-monotonic) QPC timestamp re-anchors without panicking.
        let backward = wrapped_gap.wrapping_sub(500_000);
        assert_eq!(
            aligner.align_packet(backward, 480),
            QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::NonMonotonicTimestamp,
            }
        );

        // Sleep jump re-anchors instead of padding.
        let after_sleep = backward.wrapping_add(80_000_000);
        assert_eq!(
            aligner.align_packet(after_sleep, 480),
            QpcAlignAction::Reanchored {
                reason: QpcReanchorReason::LargeGap { gap_ms: 8_000 },
            }
        );
        assert_eq!(aligner.reanchor_count(), 4);
    }

    #[test]
    fn fallback_and_qpc_hot_paths_are_stack_only_and_zero_allocation() {
        assert!(!std::mem::needs_drop::<FallbackConfig>());
        assert!(!std::mem::needs_drop::<FallbackObservation>());
        assert!(!std::mem::needs_drop::<FallbackDecision>());
        assert!(!std::mem::needs_drop::<WindowsLoopbackFallbackMachine>());
        assert!(!std::mem::needs_drop::<QpcTimelineAligner>());
        assert!(!std::mem::needs_drop::<QpcAlignAction>());

        let t0 = Instant::now();
        let mut sm = WindowsLoopbackFallbackMachine::new(
            FallbackConfig::default(),
            WindowsLoopbackMode::ProcessLoopback,
        );
        let mut aligner = QpcTimelineAligner::new(48_000);
        let mut qpc = 10_000_000u64;

        for i in 0..100_000u64 {
            let action = aligner.align_packet(qpc, 480);
            debug_assert_eq!(action, QpcAlignAction::Aligned);
            qpc = qpc.wrapping_add(100_000);

            let decision = sm.observe(obs_at(
                t0 + Duration::from_millis(i * 10),
                0.05,
                0.02,
                true,
                false,
            ));
            debug_assert_eq!(decision, FallbackDecision::Stay);
        }

        assert_eq!(aligner.emitted_frames_since_anchor(), 48_000_000);
        assert_eq!(sm.fallback_count(), 0);
    }

    #[test]
    fn select_process_loopback_excluded_pid_prefers_active_blacklisted_root_else_self() {
        use crate::detect::{AttributedApp, AttributionSource};

        let blacklist = BlacklistConfig::default();
        let make_win_snap = |pid: i32, root_pid: i32, exe: &str, out: bool, is_self: bool| {
            AudioProcessSnapshot {
                audio_object_id: pid as u32,
                pid,
                raw_bundle_id: Some(exe.to_ascii_lowercase()),
                attributed: AttributedApp {
                    bundle_id: exe.to_ascii_lowercase(),
                    app_name: exe.to_owned(),
                    pid: root_pid,
                    audio_object_id: root_pid as u32,
                    attribution_source: AttributionSource::ParentProcessChain,
                },
                is_running: out,
                is_running_input: false,
                is_running_output: out,
                is_self,
            }
        };

        let meeting_only = vec![
            make_win_snap(100, 100, "heard-recorder.exe", false, true),
            make_win_snap(200, 200, "Feishu.exe", true, false),
            make_win_snap(301, 300, "Spotify.exe", false, false),
        ];
        assert_eq!(
            select_process_loopback_excluded_pid(&meeting_only, &blacklist, 100),
            100
        );

        let with_spotify = vec![
            make_win_snap(100, 100, "heard-recorder.exe", false, true),
            make_win_snap(200, 200, "Feishu.exe", true, false),
            make_win_snap(301, 300, "Spotify.exe", true, false),
        ];
        assert_eq!(
            select_process_loopback_excluded_pid(&with_spotify, &blacklist, 100),
            300
        );
    }
}
