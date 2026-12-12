use crate::capture::{SampleProducer, TrackMetrics};
use anyhow::{Result, anyhow};
use cidre::{
    cat, cf,
    core_audio::{
        AggregateDevice, Device, Obj, Process, PropAddr, PropSelector, System, TapDesc, TapGuard,
        TapMuteBehavior, aggregate_device_keys as agg_keys, hardware::sub_tap_keys,
        hardware_err,
    },
    ns, os,
};
use ringbuf::traits::Producer;
use std::ffi::c_void;
use std::ptr::NonNull;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering, fence};
use std::sync::{Arc, OnceLock};
use std::time::Instant;

const SCRATCH_LEN: usize = 512;
const SEQLOCK_MAX_RETRIES: usize = 8;

const EMPIRICAL_MIN_RATE_HZ: f64 = 7_500.0;
const EMPIRICAL_MAX_RATE_HZ: f64 = 390_000.0;
const EMPIRICAL_MIN_DELTA_SECS: f64 = 0.002;
const EMPIRICAL_MAX_DELTA_SECS: f64 = 2.0;
const EMPIRICAL_MIN_WINDOW_SECS: f64 = 0.20;
const EMPIRICAL_JUMP_REL_THRESHOLD: f64 = 0.05;
const EMPIRICAL_JUMP_CONFIRM_WINDOWS: u32 = 2;
const EMPIRICAL_SPIKE_REANCHOR_COUNT: u32 = 2;
const EMPIRICAL_EMA_ALPHA: f64 = 0.25;

#[repr(C)]
struct AudioBufferListHeader {
    number_buffers: u32,
    buffers: [cat::AudioBuf; 0],
}

const _: () = assert!(
    std::mem::offset_of!(AudioBufferListHeader, buffers)
        == std::mem::offset_of!(cat::AudioBufList<1>, buffers)
);

type RawIoProcFn = extern "C" fn(
    device: Device,
    now: *const cat::AudioTimeStamp,
    input_data: *const AudioBufferListHeader,
    input_time: *const cat::AudioTimeStamp,
    output_data: *mut AudioBufferListHeader,
    output_time: *const cat::AudioTimeStamp,
    client_data: *mut c_void,
) -> os::Status;

type RawIoProcId = NonNull<c_void>;

unsafe extern "C-unwind" {
    fn AudioDeviceCreateIOProcID(
        device: Obj,
        proc: RawIoProcFn,
        client_data: *mut c_void,
        out_proc_id: *mut Option<RawIoProcId>,
    ) -> os::Status;

    fn AudioDeviceDestroyIOProcID(device: Device, proc_id: RawIoProcId) -> os::Status;

    fn AudioDeviceStart(device: Device, proc_id: Option<RawIoProcId>) -> os::Status;

    fn AudioDeviceStop(device: Device, proc_id: Option<RawIoProcId>) -> os::Status;
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct MachTimebase {
    pub numer: u32,
    pub denom: u32,
}

impl MachTimebase {
    pub fn cached() -> Self {
        static TIMEBASE: OnceLock<MachTimebase> = OnceLock::new();
        *TIMEBASE.get_or_init(|| {
            #[repr(C)]
            struct MachTimebaseInfo {
                numer: u32,
                denom: u32,
            }
            unsafe extern "C" {
                fn mach_timebase_info(info: *mut MachTimebaseInfo) -> i32;
            }
            let mut info = MachTimebaseInfo { numer: 1, denom: 1 };
            // SAFETY: `info` is a valid aligned pointer to `MachTimebaseInfo`.
            let kr = unsafe { mach_timebase_info(&mut info) };
            if kr == 0 && info.numer > 0 && info.denom > 0 {
                MachTimebase {
                    numer: info.numer,
                    denom: info.denom,
                }
            } else {
                MachTimebase { numer: 1, denom: 1 }
            }
        })
    }

    #[inline]
    pub fn host_ticks_to_nanos(self, ticks: u64) -> u64 {
        let denom = u128::from(self.denom.max(1));
        let nanos = u128::from(ticks).saturating_mul(u128::from(self.numer)) / denom;
        nanos.min(u128::from(u64::MAX)) as u64
    }
}

#[derive(Debug, Clone, Copy, PartialEq)]
pub struct TimestampSnapshot {
    pub generation: u64,
    pub sample_time: f64,
    pub host_time: u64,
    pub host_time_ns: u64,
}

pub struct TapTelemetry {
    ts_seq: AtomicU64,
    ts_generation: AtomicU64,
    ts_sample_time_bits: AtomicU64,
    ts_host_time: AtomicU64,
    ts_host_time_ns: AtomicU64,
}

impl Default for TapTelemetry {
    fn default() -> Self {
        Self::new()
    }
}

impl TapTelemetry {
    pub fn new() -> Self {
        Self {
            ts_seq: AtomicU64::new(0),
            ts_generation: AtomicU64::new(0),
            ts_sample_time_bits: AtomicU64::new(0),
            ts_host_time: AtomicU64::new(0),
            ts_host_time_ns: AtomicU64::new(0),
        }
    }

    #[inline]
    fn publish_timestamp(
        &self,
        generation: u64,
        sample_time: f64,
        host_time: u64,
        host_time_ns: u64,
    ) {
        let seq = self.ts_seq.load(Ordering::Relaxed);
        self.ts_seq.store(seq.wrapping_add(1), Ordering::Release);
        self.ts_generation.store(generation, Ordering::Relaxed);
        self.ts_sample_time_bits
            .store(sample_time.to_bits(), Ordering::Relaxed);
        self.ts_host_time.store(host_time, Ordering::Relaxed);
        self.ts_host_time_ns.store(host_time_ns, Ordering::Relaxed);
        self.ts_seq.store(seq.wrapping_add(2), Ordering::Release);
    }

    pub fn latest_timestamp(&self) -> Option<TimestampSnapshot> {
        for _ in 0..SEQLOCK_MAX_RETRIES {
            let seq1 = self.ts_seq.load(Ordering::Acquire);
            if seq1 == 0 || (seq1 & 1) == 1 {
                std::hint::spin_loop();
                continue;
            }
            let generation = self.ts_generation.load(Ordering::Relaxed);
            let sample_time = f64::from_bits(self.ts_sample_time_bits.load(Ordering::Relaxed));
            let host_time = self.ts_host_time.load(Ordering::Relaxed);
            let host_time_ns = self.ts_host_time_ns.load(Ordering::Relaxed);
            fence(Ordering::Acquire);
            let seq2 = self.ts_seq.load(Ordering::Relaxed);
            if seq1 == seq2 {
                return Some(TimestampSnapshot {
                    generation,
                    sample_time,
                    host_time,
                    host_time_ns,
                });
            }
        }
        None
    }
}

pub struct EmpiricalSampleRateEstimator {
    generation: Option<u64>,
    window_anchor: Option<TimestampSnapshot>,
    last_seen: Option<TimestampSnapshot>,
    smoothed_rate_hz: Option<f64>,
    pending_jump_count: u32,
    pending_jump_sum: f64,
    consecutive_rate_spikes: u32,
    rejected_discontinuities: u64,
}

impl Default for EmpiricalSampleRateEstimator {
    fn default() -> Self {
        Self::new()
    }
}

impl EmpiricalSampleRateEstimator {
    pub fn new() -> Self {
        Self {
            generation: None,
            window_anchor: None,
            last_seen: None,
            smoothed_rate_hz: None,
            pending_jump_count: 0,
            pending_jump_sum: 0.0,
            consecutive_rate_spikes: 0,
            rejected_discontinuities: 0,
        }
    }

    pub fn current_rate_hz(&self) -> Option<f64> {
        self.smoothed_rate_hz
    }

    pub fn rejected_discontinuities(&self) -> u64 {
        self.rejected_discontinuities
    }

    pub fn reset(&mut self) {
        self.generation = None;
        self.window_anchor = None;
        self.last_seen = None;
        self.smoothed_rate_hz = None;
        self.pending_jump_count = 0;
        self.pending_jump_sum = 0.0;
        self.consecutive_rate_spikes = 0;
    }

    pub fn observe(&mut self, snap: TimestampSnapshot) -> Option<f64> {
        if !snap.sample_time.is_finite() || snap.host_time_ns == 0 {
            self.rejected_discontinuities += 1;
            return None;
        }

        if self.generation != Some(snap.generation) {
            self.generation = Some(snap.generation);
            self.window_anchor = Some(snap);
            self.last_seen = Some(snap);
            self.smoothed_rate_hz = None;
            self.pending_jump_count = 0;
            self.pending_jump_sum = 0.0;
            self.consecutive_rate_spikes = 0;
            return None;
        }

        if let Some(prev) = self.last_seen {
            if snap.host_time_ns == prev.host_time_ns && snap.sample_time == prev.sample_time {
                return self.smoothed_rate_hz;
            }
            if snap.host_time_ns <= prev.host_time_ns || snap.sample_time <= prev.sample_time {
                self.rejected_discontinuities += 1;
                self.reanchor(snap);
                return None;
            }

            let step_secs = (snap.host_time_ns - prev.host_time_ns) as f64 / 1_000_000_000.0;
            if step_secs > EMPIRICAL_MAX_DELTA_SECS {
                self.rejected_discontinuities += 1;
                self.reanchor(snap);
                return None;
            }
            if step_secs >= EMPIRICAL_MIN_DELTA_SECS {
                let step_rate = (snap.sample_time - prev.sample_time) / step_secs;
                if !step_rate.is_finite()
                    || !(EMPIRICAL_MIN_RATE_HZ..=EMPIRICAL_MAX_RATE_HZ).contains(&step_rate)
                {
                    self.rejected_discontinuities += 1;
                    self.consecutive_rate_spikes += 1;
                    if self.consecutive_rate_spikes >= EMPIRICAL_SPIKE_REANCHOR_COUNT {
                        self.reanchor(snap);
                    }
                    return None;
                }
            }
        }

        self.consecutive_rate_spikes = 0;
        self.last_seen = Some(snap);
        let anchor = *self.window_anchor.get_or_insert(snap);
        if snap.host_time_ns <= anchor.host_time_ns || snap.sample_time <= anchor.sample_time {
            self.rejected_discontinuities += 1;
            self.reanchor(snap);
            return None;
        }

        let win_secs = (snap.host_time_ns - anchor.host_time_ns) as f64 / 1_000_000_000.0;
        if win_secs < EMPIRICAL_MIN_WINDOW_SECS {
            return self.smoothed_rate_hz;
        }
        if win_secs > EMPIRICAL_MAX_DELTA_SECS {
            self.rejected_discontinuities += 1;
            self.reanchor(snap);
            return None;
        }

        let window_rate = (snap.sample_time - anchor.sample_time) / win_secs;
        self.window_anchor = Some(snap);

        if !window_rate.is_finite()
            || !(EMPIRICAL_MIN_RATE_HZ..=EMPIRICAL_MAX_RATE_HZ).contains(&window_rate)
        {
            self.rejected_discontinuities += 1;
            return None;
        }

        match self.smoothed_rate_hz {
            Some(current)
                if (window_rate - current).abs() / current <= EMPIRICAL_JUMP_REL_THRESHOLD =>
            {
                self.smoothed_rate_hz =
                    Some(current + EMPIRICAL_EMA_ALPHA * (window_rate - current));
                self.pending_jump_count = 0;
                self.pending_jump_sum = 0.0;
            }
            _ => {
                if self.pending_jump_count > 0 {
                    let avg = self.pending_jump_sum / f64::from(self.pending_jump_count);
                    if (window_rate - avg).abs() / avg <= EMPIRICAL_JUMP_REL_THRESHOLD {
                        self.pending_jump_count += 1;
                        self.pending_jump_sum += window_rate;
                    } else {
                        self.rejected_discontinuities += 1;
                        self.pending_jump_count = 1;
                        self.pending_jump_sum = window_rate;
                    }
                } else {
                    self.pending_jump_count = 1;
                    self.pending_jump_sum = window_rate;
                }

                if self.pending_jump_count >= EMPIRICAL_JUMP_CONFIRM_WINDOWS {
                    let confirmed = self.pending_jump_sum / f64::from(self.pending_jump_count);
                    self.smoothed_rate_hz = Some(confirmed);
                    self.pending_jump_count = 0;
                    self.pending_jump_sum = 0.0;
                }
            }
        }

        self.smoothed_rate_hz
    }

    fn reanchor(&mut self, snap: TimestampSnapshot) {
        self.window_anchor = Some(snap);
        self.last_seen = Some(snap);
        self.pending_jump_count = 0;
        self.pending_jump_sum = 0.0;
        self.consecutive_rate_spikes = 0;
    }
}

#[derive(Debug, Clone, Default)]
pub struct TapConfig {
    pub drift_compensation: bool,
    pub excluded_audio_object_ids: Vec<u32>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TapBundleIdSupport {
    pub has_bundle_ids_selector: bool,
    pub has_process_restore_selector: bool,
}

pub fn probe_tap_bundle_id_support() -> TapBundleIdSupport {
    use cidre::objc::Obj as _;
    let desc = TapDesc::new();
    // SAFETY: Static NUL-terminated selector names registered with the Objective-C runtime.
    let (bundle_ids_sel, restore_sel) = unsafe {
        (
            cidre::objc::sel_reg_name(c"bundleIDs".as_ptr()),
            cidre::objc::sel_reg_name(c"isProcessRestoreEnabled".as_ptr()),
        )
    };
    TapBundleIdSupport {
        has_bundle_ids_selector: desc.responds_to_sel(bundle_ids_sel),
        has_process_restore_selector: desc.responds_to_sel(restore_sel),
    }
}

#[derive(Debug, Clone, Copy)]
enum TapSampleEncoding {
    Float32,
    Int16,
    Int32,
}

struct TapCallbackContext {
    producer: SampleProducer,
    metrics: Arc<TrackMetrics>,
    stream_samples_pushed: Arc<AtomicU64>,
    telemetry: Arc<TapTelemetry>,
    generation: u64,
    timebase: MachTimebase,
    encoding: TapSampleEncoding,
    armed: Arc<AtomicBool>,
}

#[derive(Debug, Clone)]
pub struct CoreAudioDeviceInfo {
    pub uid: String,
    pub sample_rate: f64,
}

pub fn default_output_device_info() -> Result<CoreAudioDeviceInfo> {
    let device = System::default_output_device()
        .map_err(|status| anyhow!("failed to query default output device: {status:?}"))?;
    let uid = device
        .uid()
        .map_err(|status| anyhow!("failed to query default output device UID: {status:?}"))?
        .to_string();
    let sample_rate = device.nominal_sample_rate().unwrap_or(0.0);
    Ok(CoreAudioDeviceInfo { uid, sample_rate })
}

pub fn default_input_device_info() -> Result<CoreAudioDeviceInfo> {
    let device = System::default_input_device()
        .map_err(|status| anyhow!("failed to query default input device: {status:?}"))?;
    let uid = device
        .uid()
        .map_err(|status| anyhow!("failed to query default input device UID: {status:?}"))?
        .to_string();
    let sample_rate = device.nominal_sample_rate().unwrap_or(0.0);
    Ok(CoreAudioDeviceInfo { uid, sample_rate })
}

extern "C-unwind" fn nominal_rate_prop_listener(
    _obj_id: Obj,
    _number_addresses: u32,
    _addresses: *const PropAddr,
    client_data: *mut AtomicBool,
) -> os::Status {
    if !client_data.is_null() {
        // SAFETY: `client_data` stays valid until `teardown_inner` removes the CoreAudio listener.
        unsafe { (*client_data).store(true, Ordering::Release) };
    }
    os::Status::NO_ERR
}

fn valid_positive_rate(rate: Option<f64>) -> Option<f64> {
    rate.filter(|&sr| sr.is_finite() && sr > 0.0)
}

fn select_initial_nominal_rate(
    output_rate: Option<f64>,
    agg_rate: Option<f64>,
    tap_format_rate: Option<f64>,
) -> Option<f64> {
    valid_positive_rate(output_rate)
        .or_else(|| valid_positive_rate(agg_rate))
        .or_else(|| valid_positive_rate(tap_format_rate))
}

fn select_stream_initial_rate(
    agg_rate: Option<f64>,
    tap_format_rate: Option<f64>,
    output_rate: Option<f64>,
) -> Option<f64> {
    valid_positive_rate(agg_rate)
        .or_else(|| valid_positive_rate(tap_format_rate))
        .or_else(|| valid_positive_rate(output_rate))
}

fn select_runtime_nominal_rate(
    initial_rate_hz: u32,
    initial_agg_rate: Option<f64>,
    output_rate: Option<f64>,
    agg_rate: Option<f64>,
) -> Option<f64> {
    let initial = f64::from(initial_rate_hz);
    match (
        valid_positive_rate(output_rate),
        valid_positive_rate(agg_rate),
    ) {
        (Some(out_r), Some(agg_r)) => {
            if (out_r - initial).abs() >= 1.0 {
                Some(out_r)
            } else if initial_agg_rate.is_some_and(|ia| (agg_r - ia).abs() >= 1.0) {
                Some(agg_r)
            } else {
                Some(out_r)
            }
        }
        (Some(out_r), None) => Some(out_r),
        (None, Some(agg_r)) => Some(agg_r),
        (None, None) => None,
    }
}

struct TeardownDecision {
    io_proc_confirmed_destroyed: bool,
    can_free_ctx: bool,
}

fn evaluate_teardown(
    had_proc_id: bool,
    stop_ok: bool,
    destroy_ok: bool,
) -> TeardownDecision {
    if !had_proc_id {
        return TeardownDecision {
            io_proc_confirmed_destroyed: true,
            can_free_ctx: true,
        };
    }
    TeardownDecision {
        io_proc_confirmed_destroyed: destroy_ok,
        can_free_ctx: stop_ok && destroy_ok,
    }
}

pub struct MacosTapCapture {
    agg_device: Option<AggregateDevice>,
    output_device_obj: Option<Obj>,
    agg_listener_registered: bool,
    output_listener_registered: bool,
    agg_rate_changed_ptr: *mut AtomicBool,
    output_rate_changed_ptr: *mut AtomicBool,
    initial_agg_rate: Option<f64>,
    tap_format_sample_rate: Option<f64>,
    proc_id: Option<RawIoProcId>,
    io_proc_confirmed_destroyed: bool,
    torn_down: bool,
    started: bool,
    ctx_ptr: *mut TapCallbackContext,
    tap_guard: Option<TapGuard>,
    tap_uuid: cidre::arc::R<ns::Uuid>,
    excluded_audio_object_ids: Vec<u32>,
    stream_samples_pushed: Arc<AtomicU64>,
    stream_initial_sample_rate: u32,
    pub tap_uid: String,
    pub sample_rate: u32,
    pub channels: u16,
    pub output_device_uid: String,
}

impl MacosTapCapture {
    pub fn start_with_shared(
        producer: SampleProducer,
        armed: Arc<AtomicBool>,
        config: &TapConfig,
        metrics: Arc<TrackMetrics>,
        telemetry: Arc<TapTelemetry>,
        generation: u64,
    ) -> std::result::Result<Self, (Option<SampleProducer>, anyhow::Error)> {
        let timebase = MachTimebase::cached();

        let output_device = match System::default_output_device() {
            Ok(dev) => dev,
            Err(status) => {
                return Err((
                    Some(producer),
                    anyhow!("failed to get default CoreAudio output device: {status:?}"),
                ));
            }
        };
        let output_uid = match output_device.uid() {
            Ok(uid) => uid,
            Err(status) => {
                return Err((
                    Some(producer),
                    anyhow!("failed to get default output device UID: {status:?}"),
                ));
            }
        };
        let output_device_uid = output_uid.to_string();

        let excluded_audio_object_ids =
            merge_self_and_excluded_ids(&config.excluded_audio_object_ids, self_audio_object_id());
        let excluded_processes = build_exclude_ns_array(&excluded_audio_object_ids);
        let mut tap_desc =
            TapDesc::with_stereo_global_tap_excluding_processes(&excluded_processes);
        debug_assert!(
            tap_desc.is_exclusive(),
            "stereoGlobalTapButExcludeProcesses must keep isExclusive = true"
        );
        let fresh_uuid = ns::Uuid::new();
        tap_desc.set_uuid(Some(&fresh_uuid));
        tap_desc.set_mute_behavior(TapMuteBehavior::Unmuted);
        tap_desc.set_private(true);

        let tap_guard = match tap_desc.create_process_tap() {
            Ok(guard) => guard,
            Err(status) => {
                return Err((
                    Some(producer),
                    anyhow!("AudioHardwareCreateProcessTap failed: {status:?}"),
                ));
            }
        };
        let tap_uid_cf = match tap_guard.uid() {
            Ok(uid) => uid,
            Err(status) => {
                return Err((Some(producer), anyhow!("failed to read tap UID: {status:?}")));
            }
        };
        let tap_uid = tap_uid_cf.to_string();

        let tap_asbd = match tap_guard.asbd() {
            Ok(asbd) => asbd,
            Err(status) => {
                return Err((
                    Some(producer),
                    anyhow!("failed to read kAudioTapPropertyFormat: {status:?}"),
                ));
            }
        };

        let drift_cf = if config.drift_compensation {
            cf::Boolean::value_true()
        } else {
            cf::Boolean::value_false()
        };

        let sub_tap_dict = cf::DictionaryOf::with_keys_values(
            &[sub_tap_keys::uid(), sub_tap_keys::drift_compensation()],
            &[tap_uid_cf.as_type_ref(), drift_cf.as_type_ref()],
        );
        let tap_array = cf::ArrayOf::from_slice(&[sub_tap_dict.as_ref()]);

        let agg_uid = cf::Uuid::new().to_cf_string();
        let agg_name = cf::str!(c"heard-recorder-tap");
        // CoreAudio Meetily topology: is_stacked=false, tap_auto_start=false (started explicitly via AudioDeviceStart).
        let agg_desc = cf::DictionaryOf::with_keys_values(
            &[
                agg_keys::name(),
                agg_keys::uid(),
                agg_keys::main_sub_device(),
                agg_keys::is_private(),
                agg_keys::is_stacked(),
                agg_keys::tap_auto_start(),
                agg_keys::tap_list(),
            ],
            &[
                agg_name.as_type_ref(),
                agg_uid.as_type_ref(),
                output_uid.as_type_ref(),
                cf::Boolean::value_true().as_type_ref(),
                cf::Boolean::value_false().as_type_ref(),
                cf::Boolean::value_false().as_type_ref(),
                tap_array.as_type_ref(),
            ],
        );

        let agg_device = match AggregateDevice::with_desc(&agg_desc) {
            Ok(dev) => dev,
            Err(status) => {
                return Err((
                    Some(producer),
                    anyhow!("AudioHardwareCreateAggregateDevice failed: {status:?}"),
                ));
            }
        };

        let output_rate = output_device.nominal_sample_rate().ok();
        let agg_rate = agg_device.nominal_sample_rate().ok();
        let initial_agg_rate = valid_positive_rate(agg_rate);
        let tap_format_sample_rate = valid_positive_rate(Some(tap_asbd.sample_rate));
        let Some(sample_rate_f64) =
            select_initial_nominal_rate(output_rate, agg_rate, tap_format_sample_rate)
        else {
            return Err((
                Some(producer),
                anyhow!("unable to determine CoreAudio Tap sample rate"),
            ));
        };
        let sample_rate = sample_rate_f64.round() as u32;
        let stream_initial_sample_rate =
            select_stream_initial_rate(agg_rate, tap_format_sample_rate, output_rate)
                .map(|sr| sr.round() as u32)
                .unwrap_or(sample_rate);

        let encoding = match resolve_encoding(&tap_asbd) {
            Ok(enc) => enc,
            Err(err) => return Err((Some(producer), err)),
        };
        let channels = tap_asbd.channels_per_frame.max(1) as u16;

        let agg_rate_changed_ptr = Box::into_raw(Box::new(AtomicBool::new(false)));
        let output_rate_changed_ptr = Box::into_raw(Box::new(AtomicBool::new(false)));
        let nominal_addr = PropSelector::DEVICE_NOMINAL_SAMPLE_RATE.global_addr();
        let agg_listener_registered = agg_device
            .0
            .add_prop_listener(&nominal_addr, nominal_rate_prop_listener, agg_rate_changed_ptr)
            .is_ok();
        let output_listener_registered = output_device
            .0
            .add_prop_listener(
                &nominal_addr,
                nominal_rate_prop_listener,
                output_rate_changed_ptr,
            )
            .is_ok();

        let stream_samples_pushed = Arc::new(AtomicU64::new(0));
        let ctx = Box::new(TapCallbackContext {
            producer,
            metrics: Arc::clone(&metrics),
            stream_samples_pushed: Arc::clone(&stream_samples_pushed),
            telemetry: Arc::clone(&telemetry),
            generation,
            timebase,
            encoding,
            armed,
        });
        let ctx_ptr = Box::into_raw(ctx);

        let mut proc_id = None;
        // SAFETY: `agg_device.0` is live and `ctx_ptr` stays valid until teardown confirms IOProc removal.
        let create_status = unsafe {
            AudioDeviceCreateIOProcID(
                agg_device.0,
                tap_io_proc,
                ctx_ptr.cast::<c_void>(),
                &mut proc_id,
            )
        };
        if let Err(err) = create_status.result() {
            // SAFETY: `AudioDeviceCreateIOProcID` failed, so CoreAudio never registered `ctx_ptr`.
            let ctx = unsafe { Box::from_raw(ctx_ptr) };
            remove_single_rate_listener(
                Some(agg_device.0),
                agg_listener_registered,
                agg_rate_changed_ptr,
            );
            remove_single_rate_listener(
                Some(output_device.0),
                output_listener_registered,
                output_rate_changed_ptr,
            );
            return Err((
                Some(ctx.producer),
                anyhow!("AudioDeviceCreateIOProcID failed: {err:?}"),
            ));
        }
        let Some(proc_id) = proc_id else {
            // SAFETY: CoreAudio returned null IOProcID, so `ctx_ptr` is not registered.
            let ctx = unsafe { Box::from_raw(ctx_ptr) };
            remove_single_rate_listener(
                Some(agg_device.0),
                agg_listener_registered,
                agg_rate_changed_ptr,
            );
            remove_single_rate_listener(
                Some(output_device.0),
                output_listener_registered,
                output_rate_changed_ptr,
            );
            return Err((
                Some(ctx.producer),
                anyhow!("AudioDeviceCreateIOProcID returned null IOProcID"),
            ));
        };

        let dev_obj = Device(agg_device.0);
        let mut guard = Self {
            agg_device: Some(agg_device),
            output_device_obj: Some(output_device.0),
            agg_listener_registered,
            output_listener_registered,
            agg_rate_changed_ptr,
            output_rate_changed_ptr,
            initial_agg_rate,
            tap_format_sample_rate,
            proc_id: Some(proc_id),
            io_proc_confirmed_destroyed: false,
            torn_down: false,
            started: false,
            ctx_ptr,
            tap_guard: Some(tap_guard),
            tap_uuid: fresh_uuid,
            excluded_audio_object_ids,
            stream_samples_pushed,
            stream_initial_sample_rate,
            tap_uid,
            sample_rate,
            channels,
            output_device_uid,
        };

        // SAFETY: `dev_obj` and `proc_id` are valid handles owned by `guard`.
        let start_status = unsafe { AudioDeviceStart(dev_obj, Some(proc_id)) };
        if let Err(err) = start_status.result() {
            let producer = guard.teardown_inner();
            let err = anyhow!("AudioDeviceStart failed on Tap aggregate device: {err:?}");
            return Err((producer, err));
        }
        guard.started = true;

        Ok(guard)
    }

    pub fn stream_samples_pushed(&self) -> u64 {
        self.stream_samples_pushed.load(Ordering::Acquire)
    }

    pub fn stream_initial_sample_rate_hz(&self) -> u32 {
        self.stream_initial_sample_rate
    }

    pub fn excluded_audio_object_ids(&self) -> &[u32] {
        &self.excluded_audio_object_ids
    }

    pub fn update_excluded_processes(&mut self, extra_ids: &[u32]) -> Result<bool> {
        let next_ids = merge_self_and_excluded_ids(extra_ids, self_audio_object_id());
        if next_ids == self.excluded_audio_object_ids {
            return Ok(false);
        }
        let tap_guard = self
            .tap_guard
            .as_mut()
            .ok_or_else(|| anyhow!("cannot update excluded processes after Tap teardown"))?;

        let excluded_processes = build_exclude_ns_array(&next_ids);
        let mut tap_desc =
            TapDesc::with_stereo_global_tap_excluding_processes(&excluded_processes);
        debug_assert!(
            tap_desc.is_exclusive(),
            "hot-updated TapDesc must preserve isExclusive = true"
        );
        tap_desc.set_uuid(Some(&self.tap_uuid));
        tap_desc.set_mute_behavior(TapMuteBehavior::Unmuted);
        tap_desc.set_private(true);

        tap_guard
            .set_desc(tap_desc)
            .map_err(|status| anyhow!("failed to hot-update kAudioTapPropertyDescription: {status:?}"))?;
        self.excluded_audio_object_ids = next_ids;
        Ok(true)
    }

    pub fn take_nominal_rate_changed(&self) -> bool {
        let agg_changed = if self.agg_rate_changed_ptr.is_null() {
            false
        } else {
            // SAFETY: `agg_rate_changed_ptr` stays valid until teardown removes the listener.
            unsafe { (*self.agg_rate_changed_ptr).swap(false, Ordering::AcqRel) }
        };
        let out_changed = if self.output_rate_changed_ptr.is_null() {
            false
        } else {
            // SAFETY: `output_rate_changed_ptr` stays valid until teardown removes the listener.
            unsafe { (*self.output_rate_changed_ptr).swap(false, Ordering::AcqRel) }
        };
        agg_changed || out_changed
    }

    pub fn current_nominal_sample_rate(&self) -> Option<f64> {
        let output_rate = self
            .output_device_obj
            .and_then(|obj| Device(obj).nominal_sample_rate().ok());
        let agg_rate = self
            .agg_device
            .as_ref()
            .and_then(|agg| agg.nominal_sample_rate().ok());
        select_runtime_nominal_rate(
            self.sample_rate,
            self.initial_agg_rate,
            output_rate,
            agg_rate,
        )
    }

    pub fn current_stream_sample_rate_hz(&self) -> Option<u32> {
        let agg_rate = self
            .agg_device
            .as_ref()
            .and_then(|agg| agg.nominal_sample_rate().ok());
        let output_rate = self
            .output_device_obj
            .and_then(|obj| Device(obj).nominal_sample_rate().ok());
        select_stream_initial_rate(agg_rate, self.tap_format_sample_rate, output_rate)
            .map(|sr| sr.round() as u32)
    }

    pub fn stop_and_take_producer(mut self) -> Option<SampleProducer> {
        self.teardown_inner()
    }

    fn teardown_inner(&mut self) -> Option<SampleProducer> {
        if self.torn_down {
            return None;
        }
        self.torn_down = true;

        let agg_obj = self.agg_device.as_ref().map(|a| a.0);
        if !self.agg_rate_changed_ptr.is_null() {
            remove_single_rate_listener(
                agg_obj,
                self.agg_listener_registered,
                self.agg_rate_changed_ptr,
            );
            self.agg_listener_registered = false;
            self.agg_rate_changed_ptr = std::ptr::null_mut();
        }
        if !self.output_rate_changed_ptr.is_null() {
            remove_single_rate_listener(
                self.output_device_obj,
                self.output_listener_registered,
                self.output_rate_changed_ptr,
            );
            self.output_listener_registered = false;
            self.output_rate_changed_ptr = std::ptr::null_mut();
        }

        let decision = match (self.proc_id, self.agg_device.as_ref()) {
            (Some(proc_id), Some(agg)) => {
                let dev_obj = Device(agg.0);
                let stop_ok = if self.started {
                    self.started = false;
                    // SAFETY: `dev_obj` and `proc_id` are valid CoreAudio handles owned by `self`.
                    let stop_status = unsafe { AudioDeviceStop(dev_obj, Some(proc_id)) };
                    stop_status == os::Status::NO_ERR
                } else {
                    true
                };
                // SAFETY: `dev_obj` and `proc_id` are valid CoreAudio handles owned by `self`.
                let destroy_status = unsafe { AudioDeviceDestroyIOProcID(dev_obj, proc_id) };
                let destroy_ok = destroy_status == os::Status::NO_ERR;
                if destroy_ok {
                    self.proc_id = None;
                }
                evaluate_teardown(true, stop_ok, destroy_ok)
            }
            (Some(_), None) => evaluate_teardown(true, false, false),
            (None, _) => evaluate_teardown(false, true, true),
        };
        self.io_proc_confirmed_destroyed = decision.io_proc_confirmed_destroyed;

        let reclaimed_producer = if decision.can_free_ctx && !self.ctx_ptr.is_null() {
            // SAFETY: CoreAudio confirmed stop and IOProc destruction, so `tap_io_proc` cannot use `self.ctx_ptr`.
            let ctx = unsafe { Box::from_raw(self.ctx_ptr) };
            self.ctx_ptr = std::ptr::null_mut();
            Some(ctx.producer)
        } else {
            None
        };

        self.agg_device.take();
        self.tap_guard.take();
        reclaimed_producer
    }
}

impl Drop for MacosTapCapture {
    fn drop(&mut self) {
        let _ = self.teardown_inner();
    }
}

fn is_listener_removed_safely(res: os::Result) -> bool {
    match res {
        Ok(()) => true,
        Err(err) => err == hardware_err::BAD_OBJ || err == hardware_err::BAD_DEVICE,
    }
}

fn remove_single_rate_listener(obj: Option<Obj>, registered: bool, flag_ptr: *mut AtomicBool) {
    if flag_ptr.is_null() {
        return;
    }
    let removed = if registered {
        let nominal_addr = PropSelector::DEVICE_NOMINAL_SAMPLE_RATE.global_addr();
        obj.is_none_or(|o| {
            is_listener_removed_safely(o.remove_prop_listener(
                &nominal_addr,
                nominal_rate_prop_listener,
                flag_ptr,
            ))
        })
    } else {
        true
    };
    if removed {
        // SAFETY: `flag_ptr` came from `Box::into_raw` and its CoreAudio listener is unregistered.
        unsafe { drop(Box::from_raw(flag_ptr)) };
    }
}

fn self_audio_object_id() -> Option<u32> {
    let pid = std::process::id() as i32;
    if let Ok(proc_obj) = Process::with_pid(pid)
        && proc_obj.0 != Obj::UNKNOWN
    {
        return Some(proc_obj.0.0);
    }
    None
}

fn merge_self_and_excluded_ids(extra_ids: &[u32], self_obj_id: Option<u32>) -> Vec<u32> {
    let mut ids = Vec::with_capacity(extra_ids.len() + usize::from(self_obj_id.is_some()));
    if let Some(self_id) = self_obj_id
        && self_id != 0
    {
        ids.push(self_id);
    }
    ids.extend(extra_ids.iter().copied().filter(|&id| id != 0));
    ids.sort_unstable();
    ids.dedup();
    ids
}

fn build_exclude_ns_array(ids: &[u32]) -> cidre::arc::R<ns::Array<ns::Number>> {
    if ids.is_empty() {
        return ns::Array::new();
    }
    let nums: Vec<cidre::arc::R<ns::Number>> =
        ids.iter().map(|&id| ns::Number::with_u32(id)).collect();
    let refs: Vec<&ns::Number> = nums.iter().map(AsRef::as_ref).collect();
    ns::Array::from_slice(&refs)
}

fn resolve_encoding(asbd: &cat::AudioStreamBasicDesc) -> Result<TapSampleEncoding> {
    if asbd.format != cat::AudioFormat::LINEAR_PCM {
        return Err(anyhow!(
            "unsupported CoreAudio Tap format (expected Linear PCM): {:?}",
            asbd.format
        ));
    }
    if (asbd.format_flags.0 & cat::AudioFormatFlags::IS_BIG_ENDIAN.0) != 0 {
        return Err(anyhow!(
            "unsupported big-endian CoreAudio Tap PCM format: flags={:?}",
            asbd.format_flags
        ));
    }
    let is_float = (asbd.format_flags.0 & cat::AudioFormatFlags::IS_FLOAT.0) != 0;
    let is_signed_int = (asbd.format_flags.0 & cat::AudioFormatFlags::IS_SIGNED_INTEGER.0) != 0;

    if is_float && asbd.bits_per_channel == 32 {
        Ok(TapSampleEncoding::Float32)
    } else if is_signed_int && asbd.bits_per_channel == 16 {
        Ok(TapSampleEncoding::Int16)
    } else if is_signed_int && asbd.bits_per_channel == 32 {
        Ok(TapSampleEncoding::Int32)
    } else {
        Err(anyhow!(
            "unsupported CoreAudio Tap PCM layout: bits={}, flags={:?}",
            asbd.bits_per_channel,
            asbd.format_flags
        ))
    }
}

#[inline]
fn validate_timestamp(ts: &cat::AudioTimeStamp) -> Option<(f64, u64)> {
    let required = cat::AudioTimeStampFlags::SAMPLE_HOST_TIME_VALID.0;
    if (ts.flags.0 & required) != required {
        return None;
    }
    if !ts.sample_time.is_finite() || ts.host_time == 0 {
        return None;
    }
    Some((ts.sample_time, ts.host_time))
}

#[inline]
fn extract_valid_timestamp(
    input_time: *const cat::AudioTimeStamp,
    now: *const cat::AudioTimeStamp,
) -> Option<(f64, u64)> {
    if !input_time.is_null() {
        // SAFETY: CoreAudio passes valid or null `AudioTimeStamp` pointers for the IOProc duration.
        let ts = unsafe { &*input_time };
        if let Some(valid) = validate_timestamp(ts) {
            return Some(valid);
        }
    }
    if !now.is_null() {
        // SAFETY: `now` is non-null and valid for the IOProc duration.
        return validate_timestamp(unsafe { &*now });
    }
    None
}

// CoreAudio real-time IOProc: no heap allocation, disk I/O, or blocking locks.
extern "C" fn tap_io_proc(
    _device: Device,
    now: *const cat::AudioTimeStamp,
    input_data: *const AudioBufferListHeader,
    input_time: *const cat::AudioTimeStamp,
    _output_data: *mut AudioBufferListHeader,
    _output_time: *const cat::AudioTimeStamp,
    client_data: *mut c_void,
) -> os::Status {
    if client_data.is_null() || input_data.is_null() {
        return os::Status::NO_ERR;
    }

    // SAFETY: `client_data` points to the live `TapCallbackContext` for the entire
    // time this IOProc is registered and started; CoreAudio serializes invocations
    // of a single IOProc on one device.
    let ctx = unsafe { &mut *client_data.cast::<TapCallbackContext>() };
    if !ctx.armed.load(Ordering::Acquire) {
        return os::Status::NO_ERR;
    }

    let start = Instant::now();

    if let Some((sample_time, host_time)) = extract_valid_timestamp(input_time, now) {
        let host_time_ns = ctx.timebase.host_ticks_to_nanos(host_time);
        ctx.telemetry
            .publish_timestamp(ctx.generation, sample_time, host_time, host_time_ns);
    }

    // SAFETY: `input_data` is non-null and points to a valid CoreAudio `AudioBufferList`.
    let num_buffers = unsafe { (*input_data).number_buffers as usize };
    if num_buffers == 0 {
        ctx.metrics
            .record_callback(0, 0, 0, start.elapsed().as_micros() as u64);
        return os::Status::NO_ERR;
    }

    // SAFETY: `AudioBufferList` stores `num_buffers` contiguous `AudioBuf` entries at `buffers`.
    let bufs = unsafe {
        let bufs_ptr = std::ptr::addr_of!((*input_data).buffers).cast::<cat::AudioBuf>();
        std::slice::from_raw_parts(bufs_ptr, num_buffers)
    };

    let mut sink = ScratchSink {
        scratch: [0.0f32; SCRATCH_LEN],
        len: 0,
        producer: &mut ctx.producer,
        pushed: 0,
        dropped: 0,
        nonzero: 0,
    };

    process_audio_buffers(bufs, ctx.encoding, &mut sink);

    sink.flush();

    if sink.pushed > 0 {
        ctx.stream_samples_pushed
            .fetch_add(sink.pushed as u64, Ordering::Release);
    }

    let elapsed_us = start.elapsed().as_micros() as u64;
    ctx.metrics
        .record_callback(sink.pushed, sink.dropped, sink.nonzero, elapsed_us);
    os::Status::NO_ERR
}

struct ScratchSink<'a> {
    scratch: [f32; SCRATCH_LEN],
    len: usize,
    producer: &'a mut SampleProducer,
    pushed: usize,
    dropped: usize,
    nonzero: usize,
}

impl ScratchSink<'_> {
    #[inline]
    fn push(&mut self, mono: f32) {
        if mono.abs() > 1e-7 {
            self.nonzero += 1;
        }
        self.scratch[self.len] = mono;
        self.len += 1;
        if self.len == SCRATCH_LEN {
            self.flush();
        }
    }

    #[inline]
    fn flush(&mut self) {
        if self.len > 0 {
            let written = self.producer.push_slice(&self.scratch[..self.len]);
            self.pushed += written;
            self.dropped += self.len - written;
            self.len = 0;
        }
    }
}

#[inline]
fn push_interleaved_buffer(
    buf: &cat::AudioBuf,
    encoding: TapSampleEncoding,
    sink: &mut ScratchSink<'_>,
) {
    if buf.data.is_null() || buf.data_bytes_size == 0 {
        return;
    }
    let channels = (buf.number_channels as usize).max(1);
    let inv_ch = 1.0 / (channels as f32);
    match encoding {
        TapSampleEncoding::Float32 => {
            let sample_count = (buf.data_bytes_size as usize) / std::mem::size_of::<f32>();
            // SAFETY: CoreAudio provides a valid PCM buffer of `data_bytes_size` bytes for the IOProc.
            let samples =
                unsafe { std::slice::from_raw_parts(buf.data.cast::<f32>(), sample_count) };
            for frame in samples.chunks_exact(channels) {
                let mono = if channels == 1 {
                    frame[0]
                } else {
                    let mut sum = 0.0f32;
                    for &s in frame {
                        sum += s;
                    }
                    sum * inv_ch
                };
                sink.push(mono);
            }
        }
        TapSampleEncoding::Int16 => {
            let sample_count = (buf.data_bytes_size as usize) / std::mem::size_of::<i16>();
            // SAFETY: CoreAudio provides a valid PCM buffer of `data_bytes_size` bytes for the IOProc.
            let samples =
                unsafe { std::slice::from_raw_parts(buf.data.cast::<i16>(), sample_count) };
            for frame in samples.chunks_exact(channels) {
                let mut sum = 0.0f32;
                for &s in frame {
                    sum += f32::from(s) / 32768.0;
                }
                sink.push(sum * inv_ch);
            }
        }
        TapSampleEncoding::Int32 => {
            let sample_count = (buf.data_bytes_size as usize) / std::mem::size_of::<i32>();
            // SAFETY: CoreAudio provides a valid PCM buffer of `data_bytes_size` bytes for the IOProc.
            let samples =
                unsafe { std::slice::from_raw_parts(buf.data.cast::<i32>(), sample_count) };
            for frame in samples.chunks_exact(channels) {
                let mut sum = 0.0f32;
                for &s in frame {
                    sum += (s as f64 / 2_147_483_648.0) as f32;
                }
                sink.push(sum * inv_ch);
            }
        }
    }
}

#[inline]
fn process_audio_buffers(
    bufs: &[cat::AudioBuf],
    encoding: TapSampleEncoding,
    sink: &mut ScratchSink<'_>,
) {
    let mut valid_bufs = 0usize;
    let mut single_valid: Option<&cat::AudioBuf> = None;
    for buf in bufs {
        if !buf.data.is_null() && buf.data_bytes_size > 0 {
            valid_bufs += 1;
            single_valid = Some(buf);
        }
    }

    match valid_bufs {
        0 => {}
        1 => {
            if let Some(buf) = single_valid {
                push_interleaved_buffer(buf, encoding, sink);
            }
        }
        _ => push_multi_buffers(bufs, encoding, sink),
    }
}

#[inline]
fn push_multi_buffers(
    bufs: &[cat::AudioBuf],
    encoding: TapSampleEncoding,
    sink: &mut ScratchSink<'_>,
) {
    let bytes_per_sample = match encoding {
        TapSampleEncoding::Float32 | TapSampleEncoding::Int32 => 4usize,
        TapSampleEncoding::Int16 => 2usize,
    };
    let mut frame_count = usize::MAX;
    let mut total_channels = 0usize;
    for buf in bufs {
        if buf.data.is_null() || buf.data_bytes_size == 0 {
            continue;
        }
        let channels = (buf.number_channels as usize).max(1);
        let frames = (buf.data_bytes_size as usize) / (bytes_per_sample * channels);
        frame_count = frame_count.min(frames);
        total_channels += channels;
    }
    if total_channels == 0 || frame_count == 0 || frame_count == usize::MAX {
        return;
    }

    let inv_ch = 1.0 / (total_channels as f32);
    for frame_idx in 0..frame_count {
        let mut sum = 0.0f32;
        for buf in bufs {
            if buf.data.is_null() || buf.data_bytes_size == 0 {
                continue;
            }
            let channels = (buf.number_channels as usize).max(1);
            let base = frame_idx * channels;
            for ch in 0..channels {
                let sample_idx = base + ch;
                // SAFETY: `frame_count` is bounded by every non-empty buffer's sample length.
                let sample = unsafe {
                    match encoding {
                        TapSampleEncoding::Float32 => *buf.data.cast::<f32>().add(sample_idx),
                        TapSampleEncoding::Int16 => {
                            f32::from(*buf.data.cast::<i16>().add(sample_idx)) / 32768.0
                        }
                        TapSampleEncoding::Int32 => {
                            (*buf.data.cast::<i32>().add(sample_idx) as f64 / 2_147_483_648.0)
                                as f32
                        }
                    }
                };
                sum += sample;
            }
        }
        sink.push(sum * inv_ch);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::capture::create_ring_buffer;
    use ringbuf::traits::Consumer;

    #[test]
    fn resolve_encoding_rejects_big_endian_pcm() {
        let asbd = cat::AudioStreamBasicDesc {
            sample_rate: 48_000.0,
            format: cat::AudioFormat::LINEAR_PCM,
            format_flags: cat::AudioFormatFlags(
                cat::AudioFormatFlags::IS_FLOAT.0 | cat::AudioFormatFlags::IS_BIG_ENDIAN.0,
            ),
            bytes_per_packet: 8,
            frames_per_packet: 1,
            bytes_per_frame: 8,
            channels_per_frame: 2,
            bits_per_channel: 32,
            reserved: 0,
        };
        assert!(resolve_encoding(&asbd).is_err());
    }

    #[test]
    fn validate_timestamp_rejects_missing_flags_and_non_finite_values() {
        let mut ts = cat::AudioTimeStamp::with_sample_and_host_time(1024.0, 50_000);
        assert_eq!(validate_timestamp(&ts), Some((1024.0, 50_000)));

        ts.flags = cat::AudioTimeStampFlags::SAMPLE_TIME_VALID;
        assert_eq!(validate_timestamp(&ts), None);

        ts.flags = cat::AudioTimeStampFlags::HOST_TIME_VALID;
        assert_eq!(validate_timestamp(&ts), None);

        ts.flags = cat::AudioTimeStampFlags::SAMPLE_HOST_TIME_VALID;
        ts.sample_time = f64::NAN;
        assert_eq!(validate_timestamp(&ts), None);

        ts.sample_time = 2048.0;
        ts.host_time = 0;
        assert_eq!(validate_timestamp(&ts), None);
    }

    #[test]
    fn telemetry_seqlock_publishes_and_reads_latest_timestamp() {
        let telemetry = TapTelemetry::new();
        assert_eq!(telemetry.latest_timestamp(), None);

        let tb = MachTimebase { numer: 125, denom: 3 };
        let host_ticks = 24_000_000u64;
        let nanos = tb.host_ticks_to_nanos(host_ticks);
        assert_eq!(nanos, 1_000_000_000);

        telemetry.publish_timestamp(2, 48_000.0, host_ticks, nanos);
        let snap = telemetry.latest_timestamp().unwrap();
        assert_eq!(snap.generation, 2);
        assert_eq!(snap.sample_time, 48_000.0);
        assert_eq!(snap.host_time, host_ticks);
        assert_eq!(snap.host_time_ns, 1_000_000_000);
    }

    #[test]
    fn empirical_rate_estimator_tracks_24khz_44100hz_48khz_and_rejects_discontinuities() {
        let mut est = EmpiricalSampleRateEstimator::new();
        let mut host_ns = 1_000_000_000u64;
        let mut sample_time = 0.0f64;

        for _ in 0..12 {
            let rate = est.observe(TimestampSnapshot {
                generation: 1,
                sample_time,
                host_time: host_ns,
                host_time_ns: host_ns,
            });
            host_ns += 50_000_000;
            sample_time += 1_200.0;
            if let Some(r) = rate {
                assert!((r - 24_000.0).abs() < 25.0, "unexpected rate: {r}");
            }
        }
        let measured = est.current_rate_hz().unwrap();
        assert!((measured - 24_000.0).abs() < 10.0, "got {measured}");
        assert_eq!(est.rejected_discontinuities(), 0);

        let dup = TimestampSnapshot {
            generation: 1,
            sample_time: sample_time - 1_200.0,
            host_time: host_ns - 50_000_000,
            host_time_ns: host_ns - 50_000_000,
        };
        assert_eq!(est.observe(dup), Some(measured));
        assert_eq!(est.rejected_discontinuities(), 0);

        assert_eq!(
            est.observe(TimestampSnapshot {
                generation: 1,
                sample_time: sample_time - 5_000.0,
                host_time: host_ns,
                host_time_ns: host_ns,
            }),
            None
        );
        assert_eq!(est.rejected_discontinuities(), 1);
        assert!((est.current_rate_hz().unwrap() - 24_000.0).abs() < 10.0);

        host_ns += 8_000_000_000;
        sample_time += 1_200.0;
        assert_eq!(
            est.observe(TimestampSnapshot {
                generation: 1,
                sample_time,
                host_time: host_ns,
                host_time_ns: host_ns,
            }),
            None
        );
        assert_eq!(est.rejected_discontinuities(), 2);
        assert!((est.current_rate_hz().unwrap() - 24_000.0).abs() < 10.0);

        host_ns += 50_000_000;
        sample_time += 50_000.0;
        assert_eq!(
            est.observe(TimestampSnapshot {
                generation: 1,
                sample_time,
                host_time: host_ns,
                host_time_ns: host_ns,
            }),
            None
        );
        assert_eq!(est.rejected_discontinuities(), 3);
        assert!((est.current_rate_hz().unwrap() - 24_000.0).abs() < 10.0);

        let mut gen2_ns = 20_000_000_000u64;
        let mut gen2_sample = 0.0f64;
        assert_eq!(
            est.observe(TimestampSnapshot {
                generation: 2,
                sample_time: gen2_sample,
                host_time: gen2_ns,
                host_time_ns: gen2_ns,
            }),
            None
        );
        assert_eq!(est.current_rate_hz(), None);
        for _ in 0..8 {
            gen2_ns += 50_000_000;
            gen2_sample += 2_205.0;
            est.observe(TimestampSnapshot {
                generation: 2,
                sample_time: gen2_sample,
                host_time: gen2_ns,
                host_time_ns: gen2_ns,
            });
        }
        let gen2_rate = est.current_rate_hz().unwrap();
        assert!((gen2_rate - 44_100.0).abs() < 10.0, "got {gen2_rate}");
    }

    #[test]
    fn process_audio_buffers_downmixes_null_plus_interleaved_stereo_without_doubling() {
        let (mut tx, mut rx) = create_ring_buffer(64);
        let mut stereo = [0.2_f32, 0.6_f32, -0.4_f32, 0.4_f32, 0.8_f32, 0.2_f32];
        let bufs = [
            cat::AudioBuf {
                number_channels: 2,
                data_bytes_size: 0,
                data: std::ptr::null_mut(),
            },
            cat::AudioBuf {
                number_channels: 2,
                data_bytes_size: std::mem::size_of_val(&stereo) as u32,
                data: stereo.as_mut_ptr().cast::<u8>(),
            },
        ];

        let mut sink = ScratchSink {
            scratch: [0.0f32; SCRATCH_LEN],
            len: 0,
            producer: &mut tx,
            pushed: 0,
            dropped: 0,
            nonzero: 0,
        };
        process_audio_buffers(&bufs, TapSampleEncoding::Float32, &mut sink);
        sink.flush();

        let mut out = [0.0f32; 16];
        let n = rx.pop_slice(&mut out);
        assert_eq!(n, 3);
        assert!((out[0] - 0.4).abs() < 1e-6);
        assert!(out[1].abs() < 1e-6);
        assert!((out[2] - 0.5).abs() < 1e-6);
    }

    #[test]
    fn process_audio_buffers_downmixes_non_interleaved_mono_pair() {
        let (mut tx, mut rx) = create_ring_buffer(64);
        let mut left = [0.2_f32, -0.5_f32, 1.0_f32];
        let mut right = [0.6_f32, 0.5_f32, 0.0_f32];
        let bufs = [
            cat::AudioBuf {
                number_channels: 1,
                data_bytes_size: std::mem::size_of_val(&left) as u32,
                data: left.as_mut_ptr().cast::<u8>(),
            },
            cat::AudioBuf {
                number_channels: 1,
                data_bytes_size: std::mem::size_of_val(&right) as u32,
                data: right.as_mut_ptr().cast::<u8>(),
            },
        ];

        let mut sink = ScratchSink {
            scratch: [0.0f32; SCRATCH_LEN],
            len: 0,
            producer: &mut tx,
            pushed: 0,
            dropped: 0,
            nonzero: 0,
        };
        process_audio_buffers(&bufs, TapSampleEncoding::Float32, &mut sink);
        sink.flush();

        let mut out = [0.0f32; 16];
        let n = rx.pop_slice(&mut out);
        assert_eq!(n, 3);
        assert!((out[0] - 0.4).abs() < 1e-6);
        assert!(out[1].abs() < 1e-6);
        assert!((out[2] - 0.5).abs() < 1e-6);
    }

    #[test]
    fn process_audio_buffers_downmixes_mixed_channel_multi_buffers() {
        let (mut tx, mut rx) = create_ring_buffer(64);
        let mut stereo = [0.3_f32, 0.6_f32, -0.3_f32, 0.9_f32];
        let mut mono = [0.9_f32, 0.3_f32];
        let bufs = [
            cat::AudioBuf {
                number_channels: 2,
                data_bytes_size: 0,
                data: std::ptr::null_mut(),
            },
            cat::AudioBuf {
                number_channels: 2,
                data_bytes_size: std::mem::size_of_val(&stereo) as u32,
                data: stereo.as_mut_ptr().cast::<u8>(),
            },
            cat::AudioBuf {
                number_channels: 1,
                data_bytes_size: std::mem::size_of_val(&mono) as u32,
                data: mono.as_mut_ptr().cast::<u8>(),
            },
        ];

        let mut sink = ScratchSink {
            scratch: [0.0f32; SCRATCH_LEN],
            len: 0,
            producer: &mut tx,
            pushed: 0,
            dropped: 0,
            nonzero: 0,
        };
        process_audio_buffers(&bufs, TapSampleEncoding::Float32, &mut sink);
        sink.flush();

        let mut out = [0.0f32; 16];
        let n = rx.pop_slice(&mut out);
        assert_eq!(n, 2);
        assert!((out[0] - 0.6).abs() < 1e-6);
        assert!((out[1] - 0.3).abs() < 1e-6);
    }

    #[test]
    fn teardown_decision_and_drop_never_free_ctx_when_ioproc_destroy_unconfirmed() {
        assert!(!evaluate_teardown(true, false, false).can_free_ctx);
        assert!(!evaluate_teardown(true, false, false).io_proc_confirmed_destroyed);
        assert!(!evaluate_teardown(true, false, true).can_free_ctx);
        assert!(evaluate_teardown(true, false, true).io_proc_confirmed_destroyed);
        assert!(!evaluate_teardown(true, true, false).can_free_ctx);
        assert!(!evaluate_teardown(true, true, false).io_proc_confirmed_destroyed);
        assert!(evaluate_teardown(true, true, true).can_free_ctx);
        assert!(evaluate_teardown(false, false, false).can_free_ctx);

        let (producer, _consumer) = create_ring_buffer(16);
        let metrics = Arc::new(TrackMetrics::new());
        let telemetry = Arc::new(TapTelemetry::new());
        let armed = Arc::new(AtomicBool::new(false));
        let ctx_ptr = Box::into_raw(Box::new(TapCallbackContext {
            producer,
            metrics,
            stream_samples_pushed: Arc::new(AtomicU64::new(0)),
            telemetry,
            generation: 1,
            timebase: MachTimebase { numer: 1, denom: 1 },
            encoding: TapSampleEncoding::Float32,
            armed,
        }));
        let mut sentinel = 1usize;
        let fake_proc_id = NonNull::new((&mut sentinel as *mut usize).cast::<c_void>());

        let cap = MacosTapCapture {
            agg_device: None,
            output_device_obj: None,
            agg_listener_registered: false,
            output_listener_registered: false,
            agg_rate_changed_ptr: std::ptr::null_mut(),
            output_rate_changed_ptr: std::ptr::null_mut(),
            initial_agg_rate: None,
            tap_format_sample_rate: Some(48_000.0),
            proc_id: fake_proc_id,
            io_proc_confirmed_destroyed: false,
            torn_down: false,
            started: true,
            ctx_ptr,
            tap_guard: None,
            tap_uuid: ns::Uuid::new(),
            excluded_audio_object_ids: Vec::new(),
            stream_samples_pushed: Arc::new(AtomicU64::new(0)),
            stream_initial_sample_rate: 48_000,
            tap_uid: "test-tap".to_owned(),
            sample_rate: 48_000,
            channels: 2,
            output_device_uid: "test-out".to_owned(),
        };

        assert!(cap.stop_and_take_producer().is_none());

        // SAFETY: `cap` retained `ctx_ptr` on unconfirmed IOProc destroy; reclaim it in this test.
        let reclaimed_ctx = unsafe { Box::from_raw(ctx_ptr) };
        assert_eq!(reclaimed_ctx.generation, 1);
    }

    #[test]
    fn nominal_sample_rate_selection_prefers_output_device_over_pinned_aggregate() {
        assert_eq!(
            select_initial_nominal_rate(Some(24_000.0), Some(48_000.0), Some(48_000.0)),
            Some(24_000.0)
        );
        assert_eq!(
            select_initial_nominal_rate(None, Some(48_000.0), Some(44_100.0)),
            Some(48_000.0)
        );

        assert_eq!(
            select_runtime_nominal_rate(48_000, Some(48_000.0), Some(24_000.0), Some(48_000.0)),
            Some(24_000.0)
        );
        assert_eq!(
            select_runtime_nominal_rate(48_000, Some(48_000.0), Some(48_000.0), Some(48_000.0)),
            Some(48_000.0)
        );
        assert_eq!(
            select_runtime_nominal_rate(24_000, Some(48_000.0), Some(24_000.0), Some(48_000.0)),
            Some(24_000.0)
        );
        assert_eq!(
            select_runtime_nominal_rate(48_000, Some(48_000.0), Some(48_000.0), Some(24_000.0)),
            Some(24_000.0)
        );
    }

    #[test]
    fn airpods_hfp_separates_watchdog_24khz_nominal_from_48khz_initial_stream_rate() {
        // Real AirPods 4 HFP behavior: output_device nominal is 24000 Hz while aggregate/tap delivers 48000 Hz.
        let output_rate = Some(24_000.0);
        let agg_rate = Some(48_000.0);
        let tap_asbd_rate = Some(48_000.0);

        let watchdog_initial =
            select_initial_nominal_rate(output_rate, agg_rate, tap_asbd_rate).unwrap();
        let stream_initial =
            select_stream_initial_rate(agg_rate, tap_asbd_rate, output_rate).unwrap();

        assert_eq!(watchdog_initial as u32, 24_000);
        assert_eq!(stream_initial as u32, 48_000);

        // Watchdog still sees 24k -> 48k transition when AirPods leave HFP back to A2DP.
        assert_eq!(
            select_runtime_nominal_rate(24_000, agg_rate, Some(24_000.0), agg_rate),
            Some(24_000.0)
        );
        assert_eq!(
            select_runtime_nominal_rate(24_000, agg_rate, Some(48_000.0), agg_rate),
            Some(48_000.0)
        );

        // Fallback order for initial stream rate: agg -> tap_asbd -> output.
        assert_eq!(
            select_stream_initial_rate(None, Some(48_000.0), Some(24_000.0)),
            Some(48_000.0)
        );
        assert_eq!(
            select_stream_initial_rate(None, None, Some(24_000.0)),
            Some(24_000.0)
        );
    }

    #[test]
    fn merge_self_and_excluded_ids_always_includes_self_and_deduplicates() {
        assert_eq!(
            merge_self_and_excluded_ids(&[42, 0, 17, 42, 9], Some(9)),
            vec![9, 17, 42]
        );
        assert_eq!(merge_self_and_excluded_ids(&[], Some(11)), vec![11]);
        assert_eq!(merge_self_and_excluded_ids(&[0, 5], None), vec![5]);
    }

    #[test]
    fn empirical_rate_estimator_rejects_first_window_spike_and_preserves_last_seen() {
        let mut est = EmpiricalSampleRateEstimator::new();
        let mut host_ns = 1_000_000_000u64;
        let mut sample_time = 0.0f64;
        for step in 0..=40 {
            let _ = est.observe(TimestampSnapshot {
                generation: 1,
                sample_time,
                host_time: host_ns,
                host_time_ns: host_ns,
            });
            if let Some(rate) = est.current_rate_hz() {
                assert!(
                    (rate - 48_000.0).abs() < 500.0,
                    "first-window spike polluted empirical rate to {rate} Hz at step {step}"
                );
            }
            host_ns += 25_000_000;
            sample_time += if step == 9 { 7_200.0 } else { 1_200.0 };
        }
        assert!(
            (est.current_rate_hz().unwrap() - 48_000.0).abs() < 50.0,
            "expected convergence to 48 kHz, got {:?}",
            est.current_rate_hz()
        );

        let mut est2 = EmpiricalSampleRateEstimator::new();
        let mut ns = 2_000_000_000u64;
        let mut st = 0.0f64;
        for _ in 0..20 {
            let _ = est2.observe(TimestampSnapshot {
                generation: 1,
                sample_time: st,
                host_time: ns,
                host_time_ns: ns,
            });
            ns += 25_000_000;
            st += 600.0;
        }
        assert!((est2.current_rate_hz().unwrap() - 24_000.0).abs() < 10.0);
        assert_eq!(est2.rejected_discontinuities(), 0);

        assert_eq!(
            est2.observe(TimestampSnapshot {
                generation: 1,
                sample_time: st + 50_000.0,
                host_time: ns,
                host_time_ns: ns,
            }),
            None
        );
        assert_eq!(est2.rejected_discontinuities(), 1);
        assert!((est2.current_rate_hz().unwrap() - 24_000.0).abs() < 10.0);

        ns += 25_000_000;
        st += 600.0;
        let after = est2.observe(TimestampSnapshot {
            generation: 1,
            sample_time: st,
            host_time: ns,
            host_time_ns: ns,
        });
        assert!(after.is_some());
        assert_eq!(est2.rejected_discontinuities(), 1);
        assert!((est2.current_rate_hz().unwrap() - 24_000.0).abs() < 10.0);
    }
}
