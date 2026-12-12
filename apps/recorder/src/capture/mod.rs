#[cfg(target_os = "macos")]
pub mod macos_tap;
pub mod mic;

use ringbuf::{HeapCons, HeapProd, HeapRb, traits::Split};
use std::sync::atomic::{AtomicU64, Ordering};

pub type SampleProducer = HeapProd<f32>;
pub type SampleConsumer = HeapCons<f32>;

pub fn create_ring_buffer(capacity: usize) -> (SampleProducer, SampleConsumer) {
    HeapRb::<f32>::new(capacity).split()
}

const FINE_BUCKETS: usize = 1000;
const COARSE_BUCKETS: usize = 100;
const COARSE_STEP_US: u64 = 100;
const TOTAL_BUCKETS: usize = FINE_BUCKETS + COARSE_BUCKETS + 1;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct LatencySnapshot {
    pub count: u64,
    pub max_us: u64,
    pub p99_us: u64,
}

pub struct CallbackLatencyStats {
    count: AtomicU64,
    max_us: AtomicU64,
    buckets: Box<[AtomicU64]>,
}

impl Default for CallbackLatencyStats {
    fn default() -> Self {
        Self::new()
    }
}

impl CallbackLatencyStats {
    pub fn new() -> Self {
        let mut buckets = Vec::with_capacity(TOTAL_BUCKETS);
        for _ in 0..TOTAL_BUCKETS {
            buckets.push(AtomicU64::new(0));
        }
        Self {
            count: AtomicU64::new(0),
            max_us: AtomicU64::new(0),
            buckets: buckets.into_boxed_slice(),
        }
    }

    #[inline]
    pub fn record_us(&self, us: u64) {
        self.count.fetch_add(1, Ordering::Relaxed);
        self.max_us.fetch_max(us, Ordering::Relaxed);
        let idx = Self::bucket_index(us);
        self.buckets[idx].fetch_add(1, Ordering::Relaxed);
    }

    pub fn snapshot(&self) -> LatencySnapshot {
        let count = self.count.load(Ordering::Relaxed);
        let max_us = self.max_us.load(Ordering::Relaxed);
        if count == 0 {
            return LatencySnapshot {
                count: 0,
                max_us: 0,
                p99_us: 0,
            };
        }

        let target_rank = (count.saturating_mul(99)).div_ceil(100).max(1);
        let mut cumulative = 0u64;
        let mut p99_us = max_us;

        for (idx, bucket) in self.buckets.iter().enumerate() {
            cumulative = cumulative.saturating_add(bucket.load(Ordering::Relaxed));
            if cumulative >= target_rank {
                p99_us = Self::bucket_upper_us(idx, max_us).min(max_us);
                break;
            }
        }

        LatencySnapshot {
            count,
            max_us,
            p99_us,
        }
    }

    #[inline]
    fn bucket_index(us: u64) -> usize {
        if us < FINE_BUCKETS as u64 {
            us as usize
        } else {
            let offset = (us - FINE_BUCKETS as u64) / COARSE_STEP_US;
            let idx = FINE_BUCKETS + offset as usize;
            idx.min(TOTAL_BUCKETS - 1)
        }
    }

    fn bucket_upper_us(idx: usize, observed_max_us: u64) -> u64 {
        if idx < FINE_BUCKETS {
            idx as u64
        } else if idx < FINE_BUCKETS + COARSE_BUCKETS {
            let coarse_idx = (idx - FINE_BUCKETS) as u64;
            FINE_BUCKETS as u64 + (coarse_idx + 1) * COARSE_STEP_US - 1
        } else {
            observed_max_us
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TrackMetricsSnapshot {
    pub callbacks: u64,
    pub samples_pushed: u64,
    pub samples_dropped: u64,
    pub nonzero_samples: u64,
    pub latency: LatencySnapshot,
}

pub struct TrackMetrics {
    callbacks: AtomicU64,
    samples_pushed: AtomicU64,
    samples_dropped: AtomicU64,
    nonzero_samples: AtomicU64,
    latency: CallbackLatencyStats,
}

impl Default for TrackMetrics {
    fn default() -> Self {
        Self::new()
    }
}

impl TrackMetrics {
    pub fn new() -> Self {
        Self {
            callbacks: AtomicU64::new(0),
            samples_pushed: AtomicU64::new(0),
            samples_dropped: AtomicU64::new(0),
            nonzero_samples: AtomicU64::new(0),
            latency: CallbackLatencyStats::new(),
        }
    }

    #[inline]
    pub fn record_callback(&self, pushed: usize, dropped: usize, nonzero: usize, elapsed_us: u64) {
        self.callbacks.fetch_add(1, Ordering::Relaxed);
        if pushed > 0 {
            self.samples_pushed
                .fetch_add(pushed as u64, Ordering::Relaxed);
        }
        if dropped > 0 {
            self.samples_dropped
                .fetch_add(dropped as u64, Ordering::Relaxed);
        }
        if nonzero > 0 {
            self.nonzero_samples
                .fetch_add(nonzero as u64, Ordering::Relaxed);
        }
        self.latency.record_us(elapsed_us);
    }

    pub fn snapshot(&self) -> TrackMetricsSnapshot {
        TrackMetricsSnapshot {
            callbacks: self.callbacks.load(Ordering::Relaxed),
            samples_pushed: self.samples_pushed.load(Ordering::Relaxed),
            samples_dropped: self.samples_dropped.load(Ordering::Relaxed),
            nonzero_samples: self.nonzero_samples.load(Ordering::Relaxed),
            latency: self.latency.snapshot(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn latency_stats_empty_snapshot_is_zero() {
        let stats = CallbackLatencyStats::new();
        assert_eq!(
            stats.snapshot(),
            LatencySnapshot {
                count: 0,
                max_us: 0,
                p99_us: 0,
            }
        );
    }

    #[test]
    fn latency_stats_tracks_exact_sub_millisecond_p99_and_max() {
        let stats = CallbackLatencyStats::new();
        for i in 1..=100 {
            stats.record_us(i);
        }
        let snap = stats.snapshot();
        assert_eq!(snap.count, 100);
        assert_eq!(snap.max_us, 100);
        assert_eq!(snap.p99_us, 99);
    }

    #[test]
    fn latency_stats_handles_coarse_and_overflow_buckets() {
        let stats = CallbackLatencyStats::new();
        for _ in 0..98 {
            stats.record_us(50);
        }
        stats.record_us(2_340);
        stats.record_us(15_000);

        let snap = stats.snapshot();
        assert_eq!(snap.count, 100);
        assert_eq!(snap.max_us, 15_000);
        assert!((2_300..=2_399).contains(&snap.p99_us));
    }
}
