use std::fmt;
use std::time::{Duration, Instant};

pub const DEFAULT_STALL_TIMEOUT: Duration = Duration::from_secs(3);
pub const DEFAULT_ZERO_TIMEOUT: Duration = Duration::from_secs(3);
pub const DEFAULT_DEBOUNCE_DURATION: Duration = Duration::from_millis(1_500);
pub const DEFAULT_MIC_ACTIVE_PEAK: f32 = 0.01;
pub const DEFAULT_MIC_ACTIVE_RMS: f32 = 0.003;
pub const DEFAULT_MIC_ACTIVITY_GRACE: Duration = Duration::from_millis(500);
pub const DEFAULT_ZERO_REBUILD_BASE_COOLDOWN: Duration = Duration::from_secs(10);
pub const DEFAULT_ZERO_REBUILD_MAX_COOLDOWN: Duration = Duration::from_secs(60);
pub const DEFAULT_MAX_CONSECUTIVE_ZERO_REBUILDS: u32 = 3;
pub const DEFAULT_STALL_REBUILD_BASE_COOLDOWN: Duration = Duration::from_secs(5);
pub const DEFAULT_STALL_REBUILD_MAX_COOLDOWN: Duration = Duration::from_secs(30);

#[derive(Debug, Clone, Copy)]
pub struct WatchdogConfig {
    pub stall_timeout: Duration,
    pub zero_timeout: Duration,
    pub debounce_duration: Duration,
    pub mic_active_peak_threshold: f32,
    pub mic_active_rms_threshold: f32,
    pub mic_activity_grace: Duration,
    pub zero_rebuild_base_cooldown: Duration,
    pub zero_rebuild_max_cooldown: Duration,
    pub max_consecutive_zero_rebuilds: u32,
    pub stall_rebuild_base_cooldown: Duration,
    pub stall_rebuild_max_cooldown: Duration,
}

impl Default for WatchdogConfig {
    fn default() -> Self {
        Self {
            stall_timeout: DEFAULT_STALL_TIMEOUT,
            zero_timeout: DEFAULT_ZERO_TIMEOUT,
            debounce_duration: DEFAULT_DEBOUNCE_DURATION,
            mic_active_peak_threshold: DEFAULT_MIC_ACTIVE_PEAK,
            mic_active_rms_threshold: DEFAULT_MIC_ACTIVE_RMS,
            mic_activity_grace: DEFAULT_MIC_ACTIVITY_GRACE,
            zero_rebuild_base_cooldown: DEFAULT_ZERO_REBUILD_BASE_COOLDOWN,
            zero_rebuild_max_cooldown: DEFAULT_ZERO_REBUILD_MAX_COOLDOWN,
            max_consecutive_zero_rebuilds: DEFAULT_MAX_CONSECUTIVE_ZERO_REBUILDS,
            stall_rebuild_base_cooldown: DEFAULT_STALL_REBUILD_BASE_COOLDOWN,
            stall_rebuild_max_cooldown: DEFAULT_STALL_REBUILD_MAX_COOLDOWN,
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RebuildReason {
    CallbackStall,
    AllZeroWithActiveMic,
    NominalSampleRateChanged { old_hz: u32, new_hz: u32 },
}

impl fmt::Display for RebuildReason {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::CallbackStall => f.write_str("callback_stall"),
            Self::AllZeroWithActiveMic => f.write_str("all_zero_with_active_mic"),
            Self::NominalSampleRateChanged { old_hz, new_hz } => {
                write!(f, "nominal_sample_rate_changed({old_hz}Hz->{new_hz}Hz)")
            }
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WatchdogEvent {
    DebounceStarted {
        reason: RebuildReason,
    },
    DebounceCancelled {
        reason: RebuildReason,
    },
    RebuildRequested {
        reason: RebuildReason,
    },
    ZeroRebuildSuppressedWarning {
        consecutive_zero_rebuilds: u32,
    },
}

#[derive(Debug, Clone, Copy)]
pub struct WatchdogSample {
    pub now: Instant,
    pub tap_callbacks: u64,
    pub tap_nonzero_samples: u64,
    pub mic_peak: f32,
    pub mic_rms: f32,
    pub nominal_rate_hz: Option<f64>,
}

#[derive(Debug, Clone, Copy)]
struct PendingDebounce {
    reason: RebuildReason,
    started_at: Instant,
    baseline_callbacks: u64,
    baseline_nonzero: u64,
}

pub struct TapWatchdog {
    config: WatchdogConfig,
    last_tap_callbacks: u64,
    last_tap_nonzero_samples: u64,
    last_callback_at: Instant,
    last_mic_active_at: Option<Instant>,
    zero_active_mic_since: Option<Instant>,
    current_nominal_rate_hz: Option<u32>,
    pending_rate_change: Option<(u32, u32)>,
    pending_debounce: Option<PendingDebounce>,
    consecutive_zero_rebuilds: u32,
    zero_cooldown_until: Option<Instant>,
    zero_warning_emitted: bool,
    consecutive_stall_rebuilds: u32,
    stall_cooldown_until: Option<Instant>,
    total_rebuilds: u64,
}

impl TapWatchdog {
    pub fn new(config: WatchdogConfig, started_at: Instant, initial_nominal_rate_hz: u32) -> Self {
        Self {
            config,
            last_tap_callbacks: 0,
            last_tap_nonzero_samples: 0,
            last_callback_at: started_at,
            last_mic_active_at: None,
            zero_active_mic_since: None,
            current_nominal_rate_hz: (initial_nominal_rate_hz > 0).then_some(initial_nominal_rate_hz),
            pending_rate_change: None,
            pending_debounce: None,
            consecutive_zero_rebuilds: 0,
            zero_cooldown_until: None,
            zero_warning_emitted: false,
            consecutive_stall_rebuilds: 0,
            stall_cooldown_until: None,
            total_rebuilds: 0,
        }
    }

    pub fn total_rebuilds(&self) -> u64 {
        self.total_rebuilds
    }

    #[cfg(test)]
    pub fn consecutive_zero_rebuilds(&self) -> u32 {
        self.consecutive_zero_rebuilds
    }

    #[cfg(test)]
    pub fn consecutive_stall_rebuilds(&self) -> u32 {
        self.consecutive_stall_rebuilds
    }

    pub fn poll(&mut self, sample: WatchdogSample) -> Option<WatchdogEvent> {
        let callbacks_advanced = sample.tap_callbacks > self.last_tap_callbacks;
        let nonzero_advanced = sample.tap_nonzero_samples > self.last_tap_nonzero_samples;

        if callbacks_advanced {
            self.last_tap_callbacks = sample.tap_callbacks;
            self.last_callback_at = sample.now;
            self.consecutive_stall_rebuilds = 0;
            self.stall_cooldown_until = None;
        }

        if nonzero_advanced {
            self.last_tap_nonzero_samples = sample.tap_nonzero_samples;
            self.zero_active_mic_since = None;
            self.consecutive_zero_rebuilds = 0;
            self.zero_cooldown_until = None;
            self.zero_warning_emitted = false;
        }

        let mic_active_now = (sample.mic_peak.is_finite()
            && sample.mic_peak >= self.config.mic_active_peak_threshold)
            || (sample.mic_rms.is_finite()
                && sample.mic_rms >= self.config.mic_active_rms_threshold);

        if mic_active_now {
            self.last_mic_active_at = Some(sample.now);
        }

        let mic_considered_active = self.last_mic_active_at.is_some_and(|at| {
            sample.now.saturating_duration_since(at) <= self.config.mic_activity_grace
        });

        if nonzero_advanced || !mic_considered_active {
            self.zero_active_mic_since = None;
        } else if callbacks_advanced && self.zero_active_mic_since.is_none() {
            self.zero_active_mic_since = Some(sample.now);
        }

        if let Some(rate_hz) = sample.nominal_rate_hz
            && rate_hz.is_finite()
            && rate_hz > 0.0
        {
            let rounded = rate_hz.round() as u32;
            match self.current_nominal_rate_hz {
                Some(old_hz) if old_hz != rounded => {
                    self.pending_rate_change = Some((old_hz, rounded));
                }
                Some(_) => {
                    self.pending_rate_change = None;
                }
                None => {
                    self.current_nominal_rate_hz = Some(rounded);
                }
            }
        }

        if let Some(mut pending) = self.pending_debounce {
            if let RebuildReason::NominalSampleRateChanged { old_hz, new_hz } = pending.reason
                && let Some(rate_hz) = sample
                    .nominal_rate_hz
                    .filter(|r| r.is_finite() && *r > 0.0)
            {
                let rounded = rate_hz.round() as u32;
                if rounded == old_hz {
                    self.pending_debounce = None;
                    self.pending_rate_change = None;
                    return Some(WatchdogEvent::DebounceCancelled {
                        reason: pending.reason,
                    });
                }
                if rounded != new_hz {
                    let updated_reason = RebuildReason::NominalSampleRateChanged {
                        old_hz,
                        new_hz: rounded,
                    };
                    pending.reason = updated_reason;
                    pending.started_at = sample.now;
                    self.pending_debounce = Some(pending);
                    self.pending_rate_change = Some((old_hz, rounded));
                    return Some(WatchdogEvent::DebounceStarted {
                        reason: updated_reason,
                    });
                }
            }

            let recovered = match pending.reason {
                RebuildReason::CallbackStall => sample.tap_callbacks > pending.baseline_callbacks,
                RebuildReason::AllZeroWithActiveMic => {
                    sample.tap_nonzero_samples > pending.baseline_nonzero
                }
                RebuildReason::NominalSampleRateChanged { .. } => false,
            };

            if recovered {
                self.pending_debounce = None;
                return Some(WatchdogEvent::DebounceCancelled {
                    reason: pending.reason,
                });
            }

            if sample.now.saturating_duration_since(pending.started_at)
                >= self.config.debounce_duration
            {
                self.pending_debounce = None;
                return Some(WatchdogEvent::RebuildRequested {
                    reason: pending.reason,
                });
            }

            return None;
        }

        if let Some((old_hz, new_hz)) = self.pending_rate_change {
            let reason = RebuildReason::NominalSampleRateChanged { old_hz, new_hz };
            self.start_debounce(reason, sample);
            return Some(WatchdogEvent::DebounceStarted { reason });
        }

        if sample.now.saturating_duration_since(self.last_callback_at) >= self.config.stall_timeout
            && !self
                .stall_cooldown_until
                .is_some_and(|until| sample.now < until)
        {
            let reason = RebuildReason::CallbackStall;
            self.start_debounce(reason, sample);
            return Some(WatchdogEvent::DebounceStarted { reason });
        }

        if let Some(since) = self.zero_active_mic_since
            && sample.now.saturating_duration_since(since) >= self.config.zero_timeout
        {
            if self.consecutive_zero_rebuilds >= self.config.max_consecutive_zero_rebuilds {
                if !self.zero_warning_emitted {
                    self.zero_warning_emitted = true;
                    return Some(WatchdogEvent::ZeroRebuildSuppressedWarning {
                        consecutive_zero_rebuilds: self.consecutive_zero_rebuilds,
                    });
                }
                return None;
            }

            if self
                .zero_cooldown_until
                .is_some_and(|until| sample.now < until)
            {
                return None;
            }

            let reason = RebuildReason::AllZeroWithActiveMic;
            self.start_debounce(reason, sample);
            return Some(WatchdogEvent::DebounceStarted { reason });
        }

        None
    }

    pub fn notify_rebuild_completed(
        &mut self,
        now: Instant,
        reason: RebuildReason,
        new_nominal_rate_hz: u32,
        tap_callbacks: u64,
        tap_nonzero_samples: u64,
    ) -> Option<Duration> {
        self.total_rebuilds += 1;
        self.last_callback_at = now;
        self.last_tap_callbacks = tap_callbacks;
        self.last_tap_nonzero_samples = tap_nonzero_samples;
        self.zero_active_mic_since = None;
        self.pending_rate_change = None;
        self.pending_debounce = None;
        if new_nominal_rate_hz > 0 {
            self.current_nominal_rate_hz = Some(new_nominal_rate_hz);
        }

        match reason {
            RebuildReason::CallbackStall => {
                self.consecutive_stall_rebuilds = self.consecutive_stall_rebuilds.saturating_add(1);
                let cooldown = bounded_exponential_cooldown(
                    self.config.stall_rebuild_base_cooldown,
                    self.config.stall_rebuild_max_cooldown,
                    self.consecutive_stall_rebuilds,
                );
                self.stall_cooldown_until = Some(now + cooldown);
                Some(cooldown)
            }
            RebuildReason::AllZeroWithActiveMic => {
                self.consecutive_zero_rebuilds = self.consecutive_zero_rebuilds.saturating_add(1);
                let cooldown = bounded_exponential_cooldown(
                    self.config.zero_rebuild_base_cooldown,
                    self.config.zero_rebuild_max_cooldown,
                    self.consecutive_zero_rebuilds,
                );
                self.zero_cooldown_until = Some(now + cooldown);
                Some(cooldown)
            }
            RebuildReason::NominalSampleRateChanged { .. } => None,
        }
    }

    fn start_debounce(&mut self, reason: RebuildReason, sample: WatchdogSample) {
        self.pending_debounce = Some(PendingDebounce {
            reason,
            started_at: sample.now,
            baseline_callbacks: sample.tap_callbacks,
            baseline_nonzero: sample.tap_nonzero_samples,
        });
    }
}

fn bounded_exponential_cooldown(base: Duration, max: Duration, consecutive: u32) -> Duration {
    let exp = consecutive.saturating_sub(1).min(16);
    let multiplier = 1u32.checked_shl(exp).unwrap_or(u32::MAX);
    base.saturating_mul(multiplier).min(max)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_at(
        t: Instant,
        tap_callbacks: u64,
        tap_nonzero_samples: u64,
        mic_peak: f32,
        nominal_rate_hz: Option<f64>,
    ) -> WatchdogSample {
        WatchdogSample {
            now: t,
            tap_callbacks,
            tap_nonzero_samples,
            mic_peak,
            mic_rms: mic_peak * 0.5,
            nominal_rate_hz,
        }
    }

    #[test]
    fn detects_callback_stall_and_fires_after_debounce() {
        let t0 = Instant::now();
        let mut wd = TapWatchdog::new(WatchdogConfig::default(), t0, 48_000);

        // Healthy callback at 1.0 s
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_secs(1), 10, 500, 0.0, Some(48_000.0))),
            None
        );

        // Still stalled at 3.9 s (2.9 s since last callback -> under 3.0 s threshold)
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_millis(3_900), 10, 500, 0.0, Some(48_000.0))),
            None
        );

        // At 4.0 s (3.0 s since last callback) -> starts 1.5 s debounce
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_secs(4), 10, 500, 0.0, Some(48_000.0))),
            Some(WatchdogEvent::DebounceStarted {
                reason: RebuildReason::CallbackStall,
            })
        );

        // At 5.4 s (1.4 s into debounce) -> still waiting
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_millis(5_400), 10, 500, 0.0, Some(48_000.0))),
            None
        );

        // At 5.5 s (1.5 s into debounce) -> requests rebuild
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_millis(5_500), 10, 500, 0.0, Some(48_000.0))),
            Some(WatchdogEvent::RebuildRequested {
                reason: RebuildReason::CallbackStall,
            })
        );
    }

    #[test]
    fn cancels_callback_stall_debounce_when_callbacks_resume() {
        let t0 = Instant::now();
        let mut wd = TapWatchdog::new(WatchdogConfig::default(), t0, 48_000);

        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_secs(3), 0, 0, 0.0, Some(48_000.0))),
            Some(WatchdogEvent::DebounceStarted {
                reason: RebuildReason::CallbackStall,
            })
        );

        // Callbacks resume 0.8 s into the 1.5 s debounce -> cancel rebuild!
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_millis(3_800), 1, 0, 0.0, Some(48_000.0))),
            Some(WatchdogEvent::DebounceCancelled {
                reason: RebuildReason::CallbackStall,
            })
        );

        // Subsequent polls remain healthy
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_secs(5), 5, 100, 0.0, Some(48_000.0))),
            None
        );
    }

    #[test]
    fn detects_all_zero_with_active_mic_and_cancels_when_nonzero_resumes() {
        let t0 = Instant::now();
        let mut wd = TapWatchdog::new(WatchdogConfig::default(), t0, 48_000);

        // Silent mic + all-zero Tap for 5 s must NOT trigger rebuild
        for sec in 1..=5 {
            assert_eq!(
                wd.poll(sample_at(
                    t0 + Duration::from_secs(sec),
                    sec * 10,
                    0,
                    0.0005,
                    Some(48_000.0),
                )),
                None
            );
        }

        // Now local mic becomes active while Tap keeps delivering all-zero callbacks
        let active_start = t0 + Duration::from_secs(6);
        assert_eq!(
            wd.poll(sample_at(active_start, 70, 0, 0.08, Some(48_000.0))),
            None
        );
        // Keep mic active through 2.9 s (with a short 300ms pause inside 500ms grace)
        assert_eq!(
            wd.poll(sample_at(
                active_start + Duration::from_secs(1),
                80,
                0,
                0.08,
                Some(48_000.0),
            )),
            None
        );
        assert_eq!(
            wd.poll(sample_at(
                active_start + Duration::from_millis(1_300),
                83,
                0,
                0.0,
                Some(48_000.0),
            )),
            None
        );
        assert_eq!(
            wd.poll(sample_at(
                active_start + Duration::from_millis(1_400),
                84,
                0,
                0.08,
                Some(48_000.0),
            )),
            None
        );
        assert_eq!(
            wd.poll(sample_at(
                active_start + Duration::from_millis(2_900),
                99,
                0,
                0.08,
                Some(48_000.0),
            )),
            None
        );

        // At +3.0 s -> starts 1.5 s debounce
        assert_eq!(
            wd.poll(sample_at(
                active_start + Duration::from_secs(3),
                100,
                0,
                0.08,
                Some(48_000.0),
            )),
            Some(WatchdogEvent::DebounceStarted {
                reason: RebuildReason::AllZeroWithActiveMic,
            })
        );

        // Non-zero system audio resumes at +4.0 s (1.0 s into debounce) -> cancels rebuild!
        assert_eq!(
            wd.poll(sample_at(
                active_start + Duration::from_secs(4),
                110,
                64,
                0.08,
                Some(48_000.0),
            )),
            Some(WatchdogEvent::DebounceCancelled {
                reason: RebuildReason::AllZeroWithActiveMic,
            })
        );
    }

    #[test]
    fn enforces_exponential_backoff_and_bounded_zero_rebuilds_with_warning() {
        let t0 = Instant::now();
        let cfg = WatchdogConfig {
            stall_timeout: Duration::from_secs(3),
            zero_timeout: Duration::from_secs(3),
            debounce_duration: Duration::from_millis(1_500),
            zero_rebuild_base_cooldown: Duration::from_secs(10),
            zero_rebuild_max_cooldown: Duration::from_secs(60),
            max_consecutive_zero_rebuilds: 3,
            ..WatchdogConfig::default()
        };
        let mut wd = TapWatchdog::new(cfg, t0, 48_000);
        let mut now = t0;
        let mut callbacks = 0u64;

        let expected_cooldowns = [
            Duration::from_secs(10),
            Duration::from_secs(20),
            Duration::from_secs(40),
        ];

        for (idx, expected_cd) in expected_cooldowns.into_iter().enumerate() {
            // Advance 3.0 s of all-zero callbacks with active mic
            for _ in 0..4 {
                callbacks += 10;
                let ev = wd.poll(sample_at(now, callbacks, 0, 0.1, Some(48_000.0)));
                if ev.is_some() {
                    assert_eq!(
                        ev,
                        Some(WatchdogEvent::DebounceStarted {
                            reason: RebuildReason::AllZeroWithActiveMic,
                        })
                    );
                    break;
                }
                now += Duration::from_secs(1);
            }

            // Wait 1.5 s debounce
            now += Duration::from_millis(1_500);
            callbacks += 10;
            assert_eq!(
                wd.poll(sample_at(now, callbacks, 0, 0.1, Some(48_000.0))),
                Some(WatchdogEvent::RebuildRequested {
                    reason: RebuildReason::AllZeroWithActiveMic,
                })
            );

            let cd = wd
                .notify_rebuild_completed(
                    now,
                    RebuildReason::AllZeroWithActiveMic,
                    48_000,
                    callbacks,
                    0,
                )
                .unwrap();
            assert_eq!(cd, expected_cd);
            assert_eq!(wd.consecutive_zero_rebuilds(), (idx + 1) as u32);

            // During cooldown (e.g., +4 s), even after > zero_timeout, must NOT trigger rebuild
            if idx < 2 {
                now += Duration::from_secs(1);
                callbacks += 10;
                assert_eq!(wd.poll(sample_at(now, callbacks, 0, 0.1, Some(48_000.0))), None);
                now += Duration::from_secs(4);
                callbacks += 10;
                assert_eq!(wd.poll(sample_at(now, callbacks, 0, 0.1, Some(48_000.0))), None);

                // Jump past cooldown
                now += expected_cd;
            }
        }

        // After 3rd consecutive zero-only rebuild, once zero_timeout elapses again,
        // watchdog emits warning once and suppresses further zero-only rebuilds.
        now += Duration::from_secs(1);
        callbacks += 10;
        assert_eq!(wd.poll(sample_at(now, callbacks, 0, 0.1, Some(48_000.0))), None);
        now += Duration::from_secs(3);
        callbacks += 10;
        assert_eq!(
            wd.poll(sample_at(now, callbacks, 0, 0.1, Some(48_000.0))),
            Some(WatchdogEvent::ZeroRebuildSuppressedWarning {
                consecutive_zero_rebuilds: 3,
            })
        );

        // Further zero-only polls must NOT thrash or re-emit warning
        for _ in 0..5 {
            now += Duration::from_secs(5);
            callbacks += 10;
            assert_eq!(wd.poll(sample_at(now, callbacks, 0, 0.1, Some(48_000.0))), None);
        }
        assert_eq!(wd.total_rebuilds(), 3);

        // Once non-zero system audio appears, consecutive counter resets cleanly
        now += Duration::from_secs(1);
        callbacks += 10;
        assert_eq!(wd.poll(sample_at(now, callbacks, 128, 0.1, Some(48_000.0))), None);
        assert_eq!(wd.consecutive_zero_rebuilds(), 0);
    }

    #[test]
    fn nominal_sample_rate_change_debounces_and_cancels_on_bounce_back() {
        let t0 = Instant::now();
        let mut wd = TapWatchdog::new(WatchdogConfig::default(), t0, 48_000);

        // Bluetooth switches 48k -> 24k
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_millis(200), 5, 100, 0.0, Some(24_000.0))),
            Some(WatchdogEvent::DebounceStarted {
                reason: RebuildReason::NominalSampleRateChanged {
                    old_hz: 48_000,
                    new_hz: 24_000,
                },
            })
        );

        // Bounces back to 48k within 1.5 s -> cancelled!
        assert_eq!(
            wd.poll(sample_at(t0 + Duration::from_millis(900), 10, 200, 0.0, Some(48_000.0))),
            Some(WatchdogEvent::DebounceCancelled {
                reason: RebuildReason::NominalSampleRateChanged {
                    old_hz: 48_000,
                    new_hz: 24_000,
                },
            })
        );

        // Sustained switch to 24k -> fires after 1.5 s
        let t1 = t0 + Duration::from_secs(2);
        assert_eq!(
            wd.poll(sample_at(t1, 15, 300, 0.0, Some(24_000.0))),
            Some(WatchdogEvent::DebounceStarted {
                reason: RebuildReason::NominalSampleRateChanged {
                    old_hz: 48_000,
                    new_hz: 24_000,
                },
            })
        );
        assert_eq!(
            wd.poll(sample_at(t1 + Duration::from_millis(1_500), 25, 400, 0.0, Some(24_000.0))),
            Some(WatchdogEvent::RebuildRequested {
                reason: RebuildReason::NominalSampleRateChanged {
                    old_hz: 48_000,
                    new_hz: 24_000,
                },
            })
        );
    }

    #[test]
    fn second_nominal_rate_change_during_debounce_resets_timer_and_reason() {
        let t0 = Instant::now();
        let mut wd = TapWatchdog::new(WatchdogConfig::default(), t0, 48_000);

        assert_eq!(
            wd.poll(sample_at(t0, 5, 100, 0.0, Some(24_000.0))),
            Some(WatchdogEvent::DebounceStarted {
                reason: RebuildReason::NominalSampleRateChanged {
                    old_hz: 48_000,
                    new_hz: 24_000,
                },
            })
        );

        assert_eq!(
            wd.poll(sample_at(
                t0 + Duration::from_millis(1_475),
                10,
                200,
                0.0,
                Some(16_000.0),
            )),
            Some(WatchdogEvent::DebounceStarted {
                reason: RebuildReason::NominalSampleRateChanged {
                    old_hz: 48_000,
                    new_hz: 16_000,
                },
            })
        );

        assert_eq!(
            wd.poll(sample_at(
                t0 + Duration::from_millis(1_500),
                11,
                210,
                0.0,
                Some(16_000.0),
            )),
            None
        );
        assert_eq!(
            wd.poll(sample_at(
                t0 + Duration::from_millis(2_950),
                20,
                300,
                0.0,
                Some(16_000.0),
            )),
            None
        );
        assert_eq!(
            wd.poll(sample_at(
                t0 + Duration::from_millis(2_975),
                21,
                310,
                0.0,
                Some(16_000.0),
            )),
            Some(WatchdogEvent::RebuildRequested {
                reason: RebuildReason::NominalSampleRateChanged {
                    old_hz: 48_000,
                    new_hz: 16_000,
                },
            })
        );
    }

    #[test]
    fn continuous_callback_stall_uses_bounded_exponential_backoff_and_resets_on_real_callback() {
        let t0 = Instant::now();
        let mut wd = TapWatchdog::new(WatchdogConfig::default(), t0, 48_000);
        let mut rebuild_times_ms = Vec::new();
        let mut cooldowns_secs = Vec::new();

        for step in 1..=3_200 {
            let now = t0 + Duration::from_millis(step * 25);
            if let Some(WatchdogEvent::RebuildRequested {
                reason: RebuildReason::CallbackStall,
            }) = wd.poll(sample_at(now, 0, 0, 0.0, Some(48_000.0)))
            {
                rebuild_times_ms.push(step * 25);
                let cd = wd
                    .notify_rebuild_completed(now, RebuildReason::CallbackStall, 48_000, 0, 0)
                    .expect("CallbackStall rebuild should return bounded backoff cooldown");
                cooldowns_secs.push(cd.as_secs());
            }
        }

        assert_eq!(rebuild_times_ms[0], 4_500);
        assert_eq!(cooldowns_secs, vec![5, 10, 20, 30, 30]);
        let rebuilds_in_60s = rebuild_times_ms.iter().filter(|&&ms| ms <= 60_000).count();
        assert_eq!(rebuilds_in_60s, 4);
        assert_eq!(wd.consecutive_stall_rebuilds(), 5);

        let after_callback = t0 + Duration::from_secs(81);
        assert_eq!(
            wd.poll(sample_at(after_callback, 1, 0, 0.0, Some(48_000.0))),
            None
        );
        assert_eq!(wd.consecutive_stall_rebuilds(), 0);
    }
}
