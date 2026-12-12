pub mod macos_procs;
pub mod rules;

use std::fmt;
use std::time::{Duration, Instant};

pub const MIN_HAL_DEBOUNCE: Duration = Duration::from_millis(50);
pub const MAX_HAL_DEBOUNCE: Duration = Duration::from_millis(300);
pub const DEFAULT_HAL_DEBOUNCE: Duration = Duration::from_millis(150);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AttributionSource {
    OutermostAppBundle,
    ResponsibilityXpc,
    ParentProcessChain,
    CoreAudioBundleId,
    ProcessNameFallback,
}

impl fmt::Display for AttributionSource {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::OutermostAppBundle => f.write_str("outermost_app"),
            Self::ResponsibilityXpc => f.write_str("xpc_responsibility"),
            Self::ParentProcessChain => f.write_str("parent_chain"),
            Self::CoreAudioBundleId => f.write_str("coreaudio_bundle_id"),
            Self::ProcessNameFallback => f.write_str("process_name"),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AttributedApp {
    pub bundle_id: String,
    pub app_name: String,
    pub pid: i32,
    pub audio_object_id: u32,
    pub attribution_source: AttributionSource,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AudioProcessSnapshot {
    pub audio_object_id: u32,
    pub pid: i32,
    pub raw_bundle_id: Option<String>,
    pub attributed: AttributedApp,
    pub is_running: bool,
    pub is_running_input: bool,
    pub is_running_output: bool,
    pub is_self: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
struct SnapshotDigestEntry {
    audio_object_id: u32,
    pid: i32,
    is_running: bool,
    is_running_input: bool,
    is_running_output: bool,
    is_self: bool,
    raw_bundle_id: Option<String>,
    attributed_bundle_id: String,
    attributed_app_name: String,
}

type SnapshotDigest = Vec<SnapshotDigestEntry>;

pub struct HalEventDebouncer {
    debounce: Duration,
    pending_since: Option<Instant>,
    last_digest: Option<SnapshotDigest>,
    events_received: u64,
    refreshes_triggered: u64,
    duplicates_suppressed: u64,
}

impl HalEventDebouncer {
    pub fn new(debounce: Duration) -> Self {
        Self {
            debounce: debounce.clamp(MIN_HAL_DEBOUNCE, MAX_HAL_DEBOUNCE),
            pending_since: None,
            last_digest: None,
            events_received: 0,
            refreshes_triggered: 0,
            duplicates_suppressed: 0,
        }
    }

    pub fn note_event(&mut self, now: Instant) {
        self.events_received = self.events_received.saturating_add(1);
        self.pending_since.get_or_insert(now);
    }

    pub fn has_pending_change(&self) -> bool {
        self.pending_since.is_some()
    }

    pub fn defer_retry(&mut self, now: Instant) {
        self.pending_since = Some(now);
    }

    pub fn clear_pending(&mut self) {
        self.pending_since = None;
    }

    pub fn should_refresh(&mut self, now: Instant) -> bool {
        let Some(since) = self.pending_since else {
            return false;
        };
        if now.saturating_duration_since(since) >= self.debounce {
            self.pending_since = None;
            self.refreshes_triggered = self.refreshes_triggered.saturating_add(1);
            true
        } else {
            false
        }
    }

    pub fn accept_snapshot(&mut self, snapshots: &[AudioProcessSnapshot]) -> bool {
        let mut digest: SnapshotDigest = snapshots
            .iter()
            .map(|s| SnapshotDigestEntry {
                audio_object_id: s.audio_object_id,
                pid: s.pid,
                is_running: s.is_running,
                is_running_input: s.is_running_input,
                is_running_output: s.is_running_output,
                is_self: s.is_self,
                raw_bundle_id: s.raw_bundle_id.clone(),
                attributed_bundle_id: s.attributed.bundle_id.clone(),
                attributed_app_name: s.attributed.app_name.clone(),
            })
            .collect();
        digest.sort_unstable();

        if self.last_digest.as_ref() == Some(&digest) {
            self.duplicates_suppressed = self.duplicates_suppressed.saturating_add(1);
            return false;
        }
        self.last_digest = Some(digest);
        true
    }

    #[cfg(test)]
    pub fn stats(&self) -> (u64, u64, u64) {
        (
            self.events_received,
            self.refreshes_triggered,
            self.duplicates_suppressed,
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_snapshot(id: u32, running_in: bool, running_out: bool) -> AudioProcessSnapshot {
        AudioProcessSnapshot {
            audio_object_id: id,
            pid: 1000 + id as i32,
            raw_bundle_id: Some("com.electron.lark".to_owned()),
            attributed: AttributedApp {
                bundle_id: "com.electron.lark".to_owned(),
                app_name: "Lark".to_owned(),
                pid: 1000 + id as i32,
                audio_object_id: id,
                attribution_source: AttributionSource::OutermostAppBundle,
            },
            is_running: running_in || running_out,
            is_running_input: running_in,
            is_running_output: running_out,
            is_self: false,
        }
    }

    #[test]
    fn high_frequency_callback_storm_is_debounced_and_deduplicated() {
        let t0 = Instant::now();
        let mut debouncer = HalEventDebouncer::new(Duration::from_millis(150));
        let unchanged = vec![sample_snapshot(42, true, true)];

        let mut refreshes = 0u64;
        let mut changed_notifications = 0u64;

        // Simulate 1000 rapid HAL callbacks across 1.0 second (1 callback/ms).
        for ms in 0..1_000u64 {
            let now = t0 + Duration::from_millis(ms);
            debouncer.note_event(now);
            if debouncer.should_refresh(now) {
                refreshes += 1;
                if debouncer.accept_snapshot(&unchanged) {
                    changed_notifications += 1;
                }
            }
        }

        let (events, triggered, suppressed) = debouncer.stats();
        assert_eq!(events, 1_000);
        assert_eq!(refreshes, triggered);
        assert!(
            (5..=7).contains(&refreshes),
            "expected ~6 debounced refreshes for 1000 events/sec at 150ms debounce, got {refreshes}"
        );
        assert_eq!(changed_notifications, 1);
        assert_eq!(suppressed, refreshes - 1);

        // Flush the trailing event from the end of the storm (ms=901..999).
        assert!(debouncer.should_refresh(t0 + Duration::from_millis(1_060)));
        assert!(!debouncer.accept_snapshot(&unchanged));

        // State change after storm must propagate after the debounce window elapses.
        let changed = vec![sample_snapshot(42, false, false)];
        let t_after = t0 + Duration::from_millis(1_200);
        debouncer.note_event(t_after);
        assert!(!debouncer.should_refresh(t_after + Duration::from_millis(100)));
        assert!(debouncer.should_refresh(t_after + Duration::from_millis(150)));
        assert!(debouncer.accept_snapshot(&changed));
    }

    #[test]
    fn debouncer_clamps_window_to_50_to_300_ms() {
        let t0 = Instant::now();
        let mut fast = HalEventDebouncer::new(Duration::from_millis(5));
        fast.note_event(t0);
        assert!(!fast.should_refresh(t0 + Duration::from_millis(49)));
        assert!(fast.should_refresh(t0 + Duration::from_millis(50)));

        let mut slow = HalEventDebouncer::new(Duration::from_secs(5));
        slow.note_event(t0);
        assert!(!slow.should_refresh(t0 + Duration::from_millis(299)));
        assert!(slow.should_refresh(t0 + Duration::from_millis(300)));
    }

    #[test]
    fn debouncer_accepts_late_resolved_bundle_id_app_name_and_self_flag() {
        let mut debouncer = HalEventDebouncer::new(Duration::from_millis(150));

        let unresolved = vec![AudioProcessSnapshot {
            audio_object_id: 21,
            pid: 1021,
            raw_bundle_id: None,
            attributed: AttributedApp {
                bundle_id: "pid-1021".to_owned(),
                app_name: "pid-1021".to_owned(),
                pid: 1021,
                audio_object_id: 21,
                attribution_source: AttributionSource::ProcessNameFallback,
            },
            is_running: true,
            is_running_input: false,
            is_running_output: true,
            is_self: false,
        }];
        assert!(debouncer.accept_snapshot(&unresolved));
        assert!(!debouncer.accept_snapshot(&unresolved));

        let mut resolved = unresolved.clone();
        resolved[0].raw_bundle_id = Some("com.spotify.client".to_owned());
        resolved[0].attributed.bundle_id = "com.spotify.client".to_owned();
        resolved[0].attributed.app_name = "Spotify".to_owned();
        resolved[0].attributed.attribution_source = AttributionSource::CoreAudioBundleId;
        assert!(
            debouncer.accept_snapshot(&resolved),
            "late-resolved bundle ID must not be suppressed by snapshot dedup"
        );
        assert!(!debouncer.accept_snapshot(&resolved));

        let mut self_flipped = resolved.clone();
        self_flipped[0].is_self = true;
        assert!(debouncer.accept_snapshot(&self_flipped));
    }
}
