use crate::capture::mic::{NoInputDeviceError, is_windows_not_found_hresult_code};
use crate::capture::windows_fallback::{
    QpcAlignAction, QpcTimelineAligner, WindowsLoopbackMode,
};
use crate::capture::{SampleProducer, TrackMetrics};
use crate::detect::windows_procs::ensure_com_initialized;
use anyhow::{Context, Result, bail};
use ringbuf::traits::{Observer, Producer};
use std::mem::{ManuallyDrop, size_of};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex, mpsc};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};
use wasapi::{
    AudioClient, BufferFlags, Device, DeviceEnumerator, Direction, SampleType, StreamMode,
    WasapiError, WaveFormat,
};
use windows::Win32::Media::Audio::{
    AUDIOCLIENT_ACTIVATION_PARAMS, AUDIOCLIENT_ACTIVATION_PARAMS_0,
    AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK, AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS,
    ActivateAudioInterfaceAsync, IActivateAudioInterfaceAsyncOperation,
    IActivateAudioInterfaceCompletionHandler, IActivateAudioInterfaceCompletionHandler_Impl,
    IAudioClient, PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE,
    PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE, VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK,
};
use windows::Win32::System::Com::StructuredStorage::{
    PROPVARIANT, PROPVARIANT_0, PROPVARIANT_0_0, PROPVARIANT_0_0_0,
};
use windows::Win32::System::Variant::VT_BLOB;
use windows_core::{HRESULT, IUnknown, Interface, Ref, implement};

const PROCESS_LOOPBACK_SAMPLE_RATE_HZ: usize = 48_000;
const PROCESS_LOOPBACK_CHANNELS: usize = 2;
const ACTIVATE_ASYNC_TIMEOUT: Duration = Duration::from_secs(4);
const EVENT_WAIT_TIMEOUT_MS: u32 = 50;
const SILENT_KEEPALIVE_WAIT_MS: u32 = 50;
const SCRATCH_MONO_LEN: usize = 512;

/// Heap-pinned `AUDIOCLIENT_ACTIVATION_PARAMS` + `PROPVARIANT` kept alive by the COM activation
/// callback (`AgileActivationHandler`) so that even if our 4-second timeout returns early,
/// `mmdevapi.dll`'s async worker never reads dangling stack memory.
struct PinnedActivationBlob {
    _params: Pin<Box<AUDIOCLIENT_ACTIVATION_PARAMS>>,
    prop: ManuallyDrop<PROPVARIANT>,
}

// SAFETY: `PinnedActivationBlob` is immutable after construction; `_params` is heap-pinned and
// `prop` is a read-only `VT_BLOB` descriptor referencing `_params` with no thread affinity.
unsafe impl Send for PinnedActivationBlob {}
// SAFETY: Read-only after construction; safe to share across threads until final `Arc` drop.
unsafe impl Sync for PinnedActivationBlob {}

impl PinnedActivationBlob {
    fn new(target_pid: u32, include_tree: bool) -> Arc<Self> {
        let mut params = Box::pin(AUDIOCLIENT_ACTIVATION_PARAMS {
            ActivationType: AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK,
            Anonymous: AUDIOCLIENT_ACTIVATION_PARAMS_0 {
                ProcessLoopbackParams: AUDIOCLIENT_PROCESS_LOOPBACK_PARAMS {
                    TargetProcessId: target_pid,
                    ProcessLoopbackMode: if include_tree {
                        PROCESS_LOOPBACK_MODE_INCLUDE_TARGET_PROCESS_TREE
                    } else {
                        PROCESS_LOOPBACK_MODE_EXCLUDE_TARGET_PROCESS_TREE
                    },
                },
            },
        });
        let blob_ptr = std::ptr::from_mut(params.as_mut().get_mut()).cast();
        let raw_prop = PROPVARIANT {
            Anonymous: PROPVARIANT_0 {
                Anonymous: ManuallyDrop::new(PROPVARIANT_0_0 {
                    vt: VT_BLOB,
                    wReserved1: 0,
                    wReserved2: 0,
                    wReserved3: 0,
                    Anonymous: PROPVARIANT_0_0_0 {
                        blob: windows::Win32::System::Com::BLOB {
                            cbSize: size_of::<AUDIOCLIENT_ACTIVATION_PARAMS>() as u32,
                            pBlobData: blob_ptr,
                        },
                    },
                }),
            },
        };
        Arc::new(Self {
            _params: params,
            prop: ManuallyDrop::new(raw_prop),
        })
    }

    fn prop_ptr(&self) -> *const PROPVARIANT {
        std::ptr::from_ref(&*self.prop)
    }
}

#[implement(IActivateAudioInterfaceCompletionHandler)]
struct AgileActivationHandler {
    state: Arc<(Mutex<bool>, Condvar)>,
    _activation_blob: Arc<PinnedActivationBlob>,
}

impl AgileActivationHandler {
    fn new(state: Arc<(Mutex<bool>, Condvar)>, blob: Arc<PinnedActivationBlob>) -> Self {
        Self {
            state,
            _activation_blob: blob,
        }
    }
}

impl IActivateAudioInterfaceCompletionHandler_Impl for AgileActivationHandler_Impl {
    fn ActivateCompleted(
        &self,
        _activate_operation: Ref<'_, IActivateAudioInterfaceAsyncOperation>,
    ) -> windows_core::Result<()> {
        let (lock, cvar) = &*self.state;
        if let Ok(mut completed) = lock.lock() {
            *completed = true;
            cvar.notify_one();
        }
        Ok(())
    }
}

fn activate_process_loopback_iaudioclient(
    target_pid: u32,
    include_tree: bool,
    timeout: Duration,
) -> Result<IAudioClient> {
    let blob = PinnedActivationBlob::new(target_pid, include_tree);
    let prop_ptr = blob.prop_ptr();

    let state = Arc::new((Mutex::new(false), Condvar::new()));
    let callback: IActivateAudioInterfaceCompletionHandler =
        AgileActivationHandler::new(Arc::clone(&state), Arc::clone(&blob)).into();

    // SAFETY: `prop_ptr` points to a heap-pinned `VT_BLOB` `PROPVARIANT` owned by both `blob` and
    // the COM `callback`, remaining valid even if we time out and return before `mmdevapi.dll` finishes.
    let operation = unsafe {
        ActivateAudioInterfaceAsync(
            VIRTUAL_AUDIO_DEVICE_PROCESS_LOOPBACK,
            &IAudioClient::IID,
            Some(prop_ptr),
            &callback,
        )
    }
    .context("ActivateAudioInterfaceAsync(VAD\\Process_Loopback) failed")?;

    let deadline = Instant::now() + timeout;
    let (lock, cvar) = &*state;
    let mut completed = lock
        .lock()
        .map_err(|_| anyhow::anyhow!("activation completion mutex poisoned"))?;
    while !*completed {
        let remaining = deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            drop(completed);
            drop(operation);
            bail!(
                "ActivateAudioInterfaceAsync timed out after {}ms for target_pid={target_pid}",
                timeout.as_millis()
            );
        }
        let (guard, wait_res) = cvar
            .wait_timeout(completed, remaining)
            .map_err(|_| anyhow::anyhow!("activation completion condvar poisoned"))?;
        completed = guard;
        if wait_res.timed_out() && !*completed {
            drop(completed);
            drop(operation);
            bail!(
                "ActivateAudioInterfaceAsync timed out after {}ms for target_pid={target_pid}",
                timeout.as_millis()
            );
        }
    }
    drop(completed);

    let mut activate_hr = HRESULT::default();
    let mut activated_unknown: Option<IUnknown> = None;
    // SAFETY: `operation` completed and out-parameters point to valid stack slots.
    let get_res = unsafe { operation.GetActivateResult(&mut activate_hr, &mut activated_unknown) };
    // Immediately release `IActivateAudioInterfaceAsyncOperation` per WASAPI Process Loopback quirk.
    drop(operation);

    get_res.context("IActivateAudioInterfaceAsyncOperation::GetActivateResult failed")?;
    activate_hr
        .ok()
        .context("Process Loopback activation returned failure HRESULT")?;

    let unknown = activated_unknown
        .context("Process Loopback activation succeeded but returned null IAudioClient")?;
    unknown
        .cast::<IAudioClient>()
        .context("failed to cast activated audio interface to IAudioClient")
}

#[derive(Debug, Clone, Copy)]
struct NativePcmFormat {
    sample_rate: u32,
    channels: u16,
    bits_per_sample: u16,
    sample_type: SampleType,
    bytes_per_frame: usize,
}

impl NativePcmFormat {
    fn from_waveformat(wf: &WaveFormat) -> Result<Self> {
        let sample_type = wf
            .get_subformat()
            .context("unsupported WASAPI wave subformat")?;
        let channels = wf.get_nchannels();
        let bits_per_sample = wf.get_bitspersample();
        let bytes_per_frame = wf.get_blockalign() as usize;
        if channels == 0 || bytes_per_frame == 0 {
            bail!("invalid WASAPI wave format: channels={channels}, blockalign={bytes_per_frame}");
        }
        Ok(Self {
            sample_rate: wf.get_samplespersec(),
            channels,
            bits_per_sample,
            sample_type,
            bytes_per_frame,
        })
    }

    #[inline]
    fn decode_sample(&self, bytes: &[u8]) -> f32 {
        match (self.sample_type, self.bits_per_sample) {
            (SampleType::Float, 32) if bytes.len() >= 4 => {
                f32::from_le_bytes([bytes[0], bytes[1], bytes[2], bytes[3]])
            }
            (SampleType::Float, 64) if bytes.len() >= 8 => {
                f64::from_le_bytes([
                    bytes[0], bytes[1], bytes[2], bytes[3], bytes[4], bytes[5], bytes[6], bytes[7],
                ]) as f32
            }
            (SampleType::Int, 16) if bytes.len() >= 2 => {
                f32::from(i16::from_le_bytes([bytes[0], bytes[1]])) / 32_768.0
            }
            (SampleType::Int, 24) if bytes.len() >= 3 => {
                let raw = ((i32::from(bytes[2]) << 24)
                    | (i32::from(bytes[1]) << 16)
                    | (i32::from(bytes[0]) << 8))
                    >> 8;
                (raw as f64 / 8_388_608.0) as f32
            }
            (SampleType::Int, 32) if bytes.len() >= 4 => {
                let raw = i32::from_le_bytes([bytes[0], bytes[1], bytes[2], bytes[3]]);
                (raw as f64 / 2_147_483_648.0) as f32
            }
            _ => 0.0,
        }
    }
}

#[inline]
fn push_zero_frames(frames: usize, producer: &mut SampleProducer) -> (usize, usize) {
    let zeros = [0.0f32; SCRATCH_MONO_LEN];
    let mut remaining = frames;
    let mut pushed = 0usize;
    let mut dropped = 0usize;
    while remaining > 0 {
        let n = remaining.min(SCRATCH_MONO_LEN);
        let written = producer.push_slice(&zeros[..n]);
        pushed += written;
        dropped += n - written;
        remaining -= n;
    }
    (pushed, dropped)
}

struct WasapiPacketView<'a> {
    raw_bytes: &'a [u8],
    frames: usize,
    fmt: NativePcmFormat,
    silent_flag: bool,
    pad_silence_frames: usize,
}

#[inline]
fn push_wasapi_packet_to_ring(
    packet: WasapiPacketView<'_>,
    producer: &mut SampleProducer,
    metrics: &TrackMetrics,
    armed: &AtomicBool,
) {
    let WasapiPacketView {
        raw_bytes,
        frames,
        fmt,
        silent_flag,
        pad_silence_frames,
    } = packet;
    if !armed.load(Ordering::Acquire) {
        return;
    }

    let start = Instant::now();
    let mut pushed = 0usize;
    let mut dropped = 0usize;

    let bounded_pad = pad_silence_frames.min(producer.vacant_len().saturating_sub(frames));
    if bounded_pad > 0 {
        let (p, d) = push_zero_frames(bounded_pad, producer);
        pushed += p;
        dropped += d;
    }

    if frames == 0 {
        if pushed > 0 || dropped > 0 {
            metrics.record_callback_with_level(
                pushed,
                dropped,
                0,
                0.0,
                0.0,
                start.elapsed().as_micros() as u64,
            );
        }
        return;
    }

    if silent_flag {
        let (p, d) = push_zero_frames(frames, producer);
        pushed += p;
        dropped += d;
        metrics.record_callback_with_level(
            pushed,
            dropped,
            0,
            0.0,
            0.0,
            start.elapsed().as_micros() as u64,
        );
        return;
    }

    let ch = usize::from(fmt.channels.max(1));
    let bytes_per_sample = usize::from((fmt.bits_per_sample / 8).max(1));
    let inv_ch = 1.0 / (ch as f32);

    let mut scratch = [0.0f32; SCRATCH_MONO_LEN];
    let mut scratch_len = 0usize;
    let mut nonzero = 0usize;
    let mut peak = 0.0f32;
    let mut sum_sq = 0.0f32;
    let mut decoded_frames = 0usize;

    let max_bytes = frames.saturating_mul(fmt.bytes_per_frame).min(raw_bytes.len());
    for frame_bytes in raw_bytes[..max_bytes].chunks_exact(fmt.bytes_per_frame) {
        let mono = if ch == 1 {
            fmt.decode_sample(frame_bytes)
        } else {
            let mut sum = 0.0f32;
            for c in 0..ch {
                let offset = c * bytes_per_sample;
                if offset + bytes_per_sample <= frame_bytes.len() {
                    sum += fmt.decode_sample(&frame_bytes[offset..offset + bytes_per_sample]);
                }
            }
            sum * inv_ch
        };

        let abs_mono = if mono.is_finite() { mono.abs() } else { 0.0 };
        if abs_mono > 1e-7 {
            nonzero += 1;
        }
        if abs_mono > peak {
            peak = abs_mono;
        }
        let clamped = abs_mono.min(1.0);
        sum_sq += clamped * clamped;
        decoded_frames += 1;

        scratch[scratch_len] = if mono.is_finite() { mono } else { 0.0 };
        scratch_len += 1;
        if scratch_len == SCRATCH_MONO_LEN {
            let written = producer.push_slice(&scratch[..scratch_len]);
            pushed += written;
            dropped += scratch_len - written;
            scratch_len = 0;
        }
    }

    if scratch_len > 0 {
        let written = producer.push_slice(&scratch[..scratch_len]);
        pushed += written;
        dropped += scratch_len - written;
    }

    let rms = if decoded_frames > 0 {
        (sum_sq / (decoded_frames as f32)).sqrt()
    } else {
        0.0
    };
    metrics.record_callback_with_level(
        pushed,
        dropped,
        nonzero,
        peak,
        rms,
        start.elapsed().as_micros() as u64,
    );
}

fn is_wasapi_not_found(err: &WasapiError) -> bool {
    match err {
        WasapiError::DeviceNotFound(_) => true,
        WasapiError::Windows(win_err) => is_windows_not_found_hresult_code(win_err.code().0),
        _ => false,
    }
}

fn active_endpoint_count(enumerator: &DeviceEnumerator, direction: Direction) -> Option<u32> {
    enumerator
        .get_device_collection(direction)
        .ok()
        .and_then(|collection| collection.get_nbr_devices().ok())
}

fn map_capture_endpoint_open_error(
    enumerator: &DeviceEnumerator,
    err: WasapiError,
) -> anyhow::Error {
    let active_inputs = active_endpoint_count(enumerator, Direction::Capture);
    if is_wasapi_not_found(&err) || active_inputs == Some(0) {
        anyhow::Error::new(NoInputDeviceError::new(format!(
            "Windows WASAPI reported no active input device (active_inputs={active_inputs:?}, cause={err})"
        )))
    } else {
        anyhow::Error::new(err).context("failed to open default Windows audio endpoint")
    }
}

fn map_mic_wasapi_error(err: WasapiError, context: impl Into<String>) -> anyhow::Error {
    let context = context.into();
    if is_wasapi_not_found(&err) {
        anyhow::Error::new(NoInputDeviceError::new(format!("{context}: {err}")))
    } else {
        anyhow::Error::new(err).context(context)
    }
}

fn open_device_by_id_or_default(
    enumerator: &DeviceEnumerator,
    direction: Direction,
    endpoint_id: Option<&str>,
) -> Result<(Device, String, String)> {
    let open_default = || -> Result<Device> {
        match enumerator.get_default_device(direction) {
            Ok(dev) => Ok(dev),
            Err(err) if direction == Direction::Capture => {
                Err(map_capture_endpoint_open_error(enumerator, err))
            }
            Err(err) => {
                Err(anyhow::Error::new(err).context("failed to open default Windows audio endpoint"))
            }
        }
    };
    let device = match endpoint_id {
        Some(id) => match enumerator.get_device(id) {
            Ok(dev) => dev,
            Err(_) => open_default()?,
        },
        None => open_default()?,
    };
    let dev_id = device.get_id().unwrap_or_default();
    let dev_name = device
        .get_friendlyname()
        .unwrap_or_else(|_| "<unknown-wasapi-device>".to_owned());
    Ok((device, dev_id, dev_name))
}

/// Probes whether Windows currently has an active default capture endpoint without opening an
/// audio stream. Returns a typed `NoInputDeviceError` when WASAPI reports `0x80070490` or zero
/// active capture endpoints. Must only be called from a background worker thread.
pub fn probe_default_input_device() -> Result<()> {
    ensure_com_initialized()?;
    let enumerator = DeviceEnumerator::new()
        .context("failed to create WASAPI DeviceEnumerator for microphone probe")?;
    let _ = open_device_by_id_or_default(&enumerator, Direction::Capture, None)?;
    Ok(())
}

struct SilentRenderKeepalive {
    stop_flag: Arc<AtomicBool>,
    handle: Option<JoinHandle<()>>,
}

impl SilentRenderKeepalive {
    fn start(endpoint_id: Option<String>) -> Result<Self> {
        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_bg = Arc::clone(&stop_flag);
        let (ready_tx, ready_rx) = mpsc::sync_channel::<Result<()>>(1);

        let handle = thread::Builder::new()
            .name("heard-win-silent-keepalive".to_owned())
            .spawn(move || {
                let init_res = (|| -> Result<(AudioClient, wasapi::Handle, wasapi::AudioRenderClient, usize, Vec<u8>)> {
                    ensure_com_initialized()?;
                    let enumerator = DeviceEnumerator::new()
                        .context("DeviceEnumerator::new failed for silent keepalive")?;
                    let (device, _, _) = open_device_by_id_or_default(
                        &enumerator,
                        Direction::Render,
                        endpoint_id.as_deref(),
                    )?;
                    let mut client = device
                        .get_iaudioclient()
                        .context("failed to get render IAudioClient for silent keepalive")?;
                    let mix_format = client
                        .get_mixformat()
                        .context("get_mixformat failed for silent keepalive")?;
                    let bytes_per_frame = mix_format.get_blockalign() as usize;
                    let (default_period, _min_period) = client
                        .get_device_period()
                        .context("get_device_period failed for silent keepalive")?;
                    client
                        .initialize_client(
                            &mix_format,
                            Direction::Render,
                            StreamMode::EventsShared {
                                autoconvert: false,
                                buffer_duration_hns: default_period,
                            },
                            None,
                        )
                        .context("initialize_client failed for silent keepalive")?;
                    let h_event = client
                        .set_get_eventhandle()
                        .context("set_get_eventhandle failed for silent keepalive")?;
                    let buffer_frames = client
                        .get_buffer_size()
                        .context("get_buffer_size failed for silent keepalive")?;
                    let render_client = client
                        .get_audiorenderclient()
                        .context("get_audiorenderclient failed for silent keepalive")?;

                    let silent_flags = BufferFlags {
                        silent: true,
                        ..BufferFlags::none()
                    };
                    let zeros = vec![0u8; (buffer_frames as usize).saturating_mul(bytes_per_frame)];
                    if !zeros.is_empty() {
                        render_client
                            .write_to_device(&zeros, Some(silent_flags))
                            .context("initial silent write failed for keepalive")?;
                    }

                    client
                        .start_stream()
                        .context("start_stream failed for silent keepalive")?;
                    Ok((client, h_event, render_client, bytes_per_frame, zeros))
                })();

                match init_res {
                    Ok((client, h_event, render_client, bytes_per_frame, mut zeros)) => {
                        let _ = ready_tx.send(Ok(()));
                        let silent_flags = BufferFlags {
                            silent: true,
                            ..BufferFlags::none()
                        };
                        while !stop_bg.load(Ordering::Acquire) {
                            let _ = h_event.wait_for_event(SILENT_KEEPALIVE_WAIT_MS);
                            if stop_bg.load(Ordering::Acquire) {
                                break;
                            }
                            match client.get_available_space_in_frames() {
                                Ok(avail) if avail > 0 => {
                                    let needed = (avail as usize).saturating_mul(bytes_per_frame);
                                    if zeros.len() < needed {
                                        zeros.resize(needed, 0);
                                    }
                                    if render_client
                                        .write_to_device(&zeros[..needed], Some(silent_flags))
                                        .is_err()
                                    {
                                        break;
                                    }
                                }
                                Ok(_) => {}
                                Err(_) => break,
                            }
                        }
                        let _ = client.stop_stream();
                    }
                    Err(err) => {
                        let _ = ready_tx.send(Err(err));
                    }
                }
            })
            .context("failed to spawn Windows silent render keepalive thread")?;

        match ready_rx.recv() {
            Ok(Ok(())) => Ok(Self {
                stop_flag,
                handle: Some(handle),
            }),
            Ok(Err(err)) => {
                let _ = handle.join();
                Err(err)
            }
            Err(_) => {
                let _ = handle.join();
                bail!("silent render keepalive thread terminated before signaling readiness")
            }
        }
    }
}

impl Drop for SilentRenderKeepalive {
    fn drop(&mut self) {
        self.stop_flag.store(true, Ordering::Release);
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

pub struct WindowsLoopbackConfig {
    pub mode: WindowsLoopbackMode,
    pub target_endpoint_id: Option<String>,
    pub target_process_id: Option<u32>,
    pub include_process_tree: bool,
}

impl Default for WindowsLoopbackConfig {
    fn default() -> Self {
        Self {
            mode: WindowsLoopbackMode::ProcessLoopback,
            target_endpoint_id: None,
            target_process_id: None,
            include_process_tree: false,
        }
    }
}

struct LoopbackInitSuccess {
    sample_rate: u32,
    channels: u16,
    endpoint_name: String,
    endpoint_id: String,
}

pub struct WindowsLoopbackCapture {
    pub mode: WindowsLoopbackMode,
    pub sample_rate: u32,
    pub channels: u16,
    pub endpoint_name: String,
    pub endpoint_id: String,
    pub excluded_target_pid: u32,
    pub metrics: Arc<TrackMetrics>,
    invalidated: Arc<AtomicBool>,
    stop_flag: Arc<AtomicBool>,
    handle: Option<JoinHandle<SampleProducer>>,
}

impl WindowsLoopbackCapture {
    pub fn start_with_shared(
        producer: SampleProducer,
        armed: Arc<AtomicBool>,
        config: &WindowsLoopbackConfig,
        metrics: Arc<TrackMetrics>,
    ) -> std::result::Result<Self, (Option<SampleProducer>, anyhow::Error)> {
        let mode = config.mode;
        let endpoint_id_opt = config.target_endpoint_id.clone();
        let target_pid = config.target_process_id.unwrap_or_else(std::process::id);
        let include_tree = config.include_process_tree;

        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_bg = Arc::clone(&stop_flag);
        let invalidated = Arc::new(AtomicBool::new(false));
        let invalidated_bg = Arc::clone(&invalidated);
        let metrics_bg = Arc::clone(&metrics);
        let (ready_tx, ready_rx) = mpsc::sync_channel::<
            std::result::Result<LoopbackInitSuccess, (SampleProducer, anyhow::Error)>,
        >(1);

        let spawn_res = thread::Builder::new()
            .name(format!("heard-win-{mode}"))
            .spawn(move || {
                let mut producer = producer;
                let init = init_loopback_stream(mode, endpoint_id_opt, target_pid, include_tree);
                let (client, h_event, capture_client, pcm_fmt, info, _keepalive) = match init {
                    Ok(bundle) => bundle,
                    Err(err) => {
                        let _ = ready_tx.send(Err((producer, err)));
                        let (dummy_tx, _) = crate::capture::create_ring_buffer(1);
                        return dummy_tx;
                    }
                };

                let _ = ready_tx.send(Ok(info));

                let mut aligner = QpcTimelineAligner::new(pcm_fmt.sample_rate);
                let mut scratch_bytes: Vec<u8> = Vec::with_capacity(pcm_fmt.bytes_per_frame * 2048);

                'capture: while !stop_bg.load(Ordering::Acquire) {
                    let _ = h_event.wait_for_event(EVENT_WAIT_TIMEOUT_MS);
                    if stop_bg.load(Ordering::Acquire) {
                        break;
                    }

                    loop {
                        let next_frames = match capture_client.get_next_packet_size() {
                            Ok(Some(n)) => n,
                            Ok(None) => 0,
                            Err(err) => {
                                eprintln!(
                                    "wasapi: loopback ({mode}) GetNextPacketSize failed ({err}); marking invalidated for rebuild"
                                );
                                invalidated_bg.store(true, Ordering::Release);
                                break 'capture;
                            }
                        };
                        if next_frames == 0 {
                            break;
                        }

                        let needed_bytes =
                            (next_frames as usize).saturating_mul(pcm_fmt.bytes_per_frame);
                        if scratch_bytes.len() < needed_bytes {
                            scratch_bytes.resize(needed_bytes, 0);
                        }

                        match capture_client.read_from_device(&mut scratch_bytes[..needed_bytes]) {
                            Ok((frames_read, buf_info)) => {
                                if frames_read == 0 {
                                    break;
                                }
                                let pad_frames = match aligner.align_packet_checked(
                                    buf_info.timestamp,
                                    frames_read,
                                    buf_info.flags.timestamp_error,
                                ) {
                                    QpcAlignAction::PadSilence { frames, .. } => frames,
                                    QpcAlignAction::Aligned | QpcAlignAction::Reanchored { .. } => {
                                        0
                                    }
                                };
                                push_wasapi_packet_to_ring(
                                    WasapiPacketView {
                                        raw_bytes: &scratch_bytes[..needed_bytes],
                                        frames: frames_read as usize,
                                        fmt: pcm_fmt,
                                        silent_flag: buf_info.flags.silent,
                                        pad_silence_frames: pad_frames,
                                    },
                                    &mut producer,
                                    &metrics_bg,
                                    &armed,
                                );
                            }
                            Err(err) => {
                                eprintln!(
                                    "wasapi: loopback ({mode}) read_from_device failed ({err}); marking invalidated for rebuild"
                                );
                                invalidated_bg.store(true, Ordering::Release);
                                break 'capture;
                            }
                        }
                    }
                }

                let _ = client.stop_stream();
                producer
            });

        let handle = match spawn_res {
            Ok(h) => h,
            Err(err) => {
                return Err((
                    None,
                    anyhow::Error::new(err)
                        .context("failed to spawn Windows loopback capture thread"),
                ));
            }
        };

        match ready_rx.recv() {
            Ok(Ok(info)) => Ok(Self {
                mode,
                sample_rate: info.sample_rate,
                channels: info.channels,
                endpoint_name: info.endpoint_name,
                endpoint_id: info.endpoint_id,
                excluded_target_pid: target_pid,
                metrics,
                invalidated,
                stop_flag,
                handle: Some(handle),
            }),
            Ok(Err((returned_producer, err))) => {
                let _ = handle.join();
                Err((Some(returned_producer), err))
            }
            Err(_) => {
                let _ = handle.join();
                Err((
                    None,
                    anyhow::anyhow!(
                        "Windows loopback capture thread exited before signaling readiness"
                    ),
                ))
            }
        }
    }

    pub fn is_invalidated(&self) -> bool {
        self.invalidated.load(Ordering::Acquire)
    }

    pub fn stop_and_take_producer(mut self) -> Option<SampleProducer> {
        self.stop_flag.store(true, Ordering::Release);
        self.handle.take().and_then(|h| h.join().ok())
    }
}

impl Drop for WindowsLoopbackCapture {
    fn drop(&mut self) {
        self.stop_flag.store(true, Ordering::Release);
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

type LoopbackInitBundle = (
    AudioClient,
    wasapi::Handle,
    wasapi::AudioCaptureClient,
    NativePcmFormat,
    LoopbackInitSuccess,
    Option<SilentRenderKeepalive>,
);

fn init_loopback_stream(
    mode: WindowsLoopbackMode,
    endpoint_id_opt: Option<String>,
    target_pid: u32,
    include_tree: bool,
) -> Result<LoopbackInitBundle> {
    ensure_com_initialized()?;

    match mode {
        WindowsLoopbackMode::ProcessLoopback => {
            // Red Line #3: Never call GetMixFormat/IsFormatSupported/GetStreamLatency/
            // GetDevicePeriod/GetBufferSize/IAudioClock on Process Loopback.
            // Request an explicit 48 kHz stereo float32 WAVEFORMATEX instead.
            let raw_client = activate_process_loopback_iaudioclient(
                target_pid,
                include_tree,
                ACTIVATE_ASYNC_TIMEOUT,
            )?;
            let mut client = AudioClient::from_iaudioclient(raw_client, Direction::Render);
            let desired_format = WaveFormat::new(
                32,
                32,
                SampleType::Float,
                PROCESS_LOOPBACK_SAMPLE_RATE_HZ,
                PROCESS_LOOPBACK_CHANNELS,
                None,
            );
            let pcm_fmt = NativePcmFormat::from_waveformat(&desired_format)?;

            client
                .initialize_client(
                    &desired_format,
                    Direction::Capture,
                    StreamMode::EventsShared {
                        autoconvert: true,
                        buffer_duration_hns: 0,
                    },
                    None,
                )
                .context("failed to initialize WASAPI Process Loopback client")?;

            let h_event = client
                .set_get_eventhandle()
                .context("failed to set Process Loopback event handle")?;
            let capture_client = client
                .get_audiocaptureclient()
                .context("failed to obtain Process Loopback IAudioCaptureClient")?;
            client
                .start_stream()
                .context("failed to start WASAPI Process Loopback stream")?;

            let info = LoopbackInitSuccess {
                sample_rate: pcm_fmt.sample_rate,
                channels: pcm_fmt.channels,
                endpoint_name: "VAD\\Process_Loopback".to_owned(),
                endpoint_id: format!("process_loopback(pid={target_pid},include={include_tree})"),
            };

            Ok((client, h_event, capture_client, pcm_fmt, info, None))
        }
        WindowsLoopbackMode::DeviceLoopback => {
            let enumerator = DeviceEnumerator::new()
                .context("failed to create WASAPI DeviceEnumerator for Device Loopback")?;
            let (device, dev_id, dev_name) = open_device_by_id_or_default(
                &enumerator,
                Direction::Render,
                endpoint_id_opt.as_deref(),
            )?;

            // Keep Device Loopback ticking continuously during quiet pauses via silent render keepalive.
            let keepalive = match SilentRenderKeepalive::start(Some(dev_id.clone())) {
                Ok(ka) => Some(ka),
                Err(err) => {
                    eprintln!(
                        "wasapi: warning: failed to start silent render keepalive on {dev_name:?}: {err:#}; continuing with Device Loopback"
                    );
                    None
                }
            };

            let mut client = device
                .get_iaudioclient()
                .with_context(|| format!("failed to get IAudioClient for render device {dev_name:?}"))?;
            let mix_format = client
                .get_mixformat()
                .with_context(|| format!("get_mixformat failed for render device {dev_name:?}"))?;
            let pcm_fmt = NativePcmFormat::from_waveformat(&mix_format)?;
            let (default_period, _min_period) = client
                .get_device_period()
                .with_context(|| format!("get_device_period failed for render device {dev_name:?}"))?;

            // Direction::Render device initialized with Direction::Capture automatically sets
            // AUDCLNT_STREAMFLAGS_LOOPBACK in wasapi-rs; autoconvert=false preserves native format.
            client
                .initialize_client(
                    &mix_format,
                    Direction::Capture,
                    StreamMode::EventsShared {
                        autoconvert: false,
                        buffer_duration_hns: default_period,
                    },
                    None,
                )
                .with_context(|| {
                    format!("failed to initialize Device Loopback client for {dev_name:?}")
                })?;

            let h_event = client
                .set_get_eventhandle()
                .context("failed to set Device Loopback event handle")?;
            let capture_client = client
                .get_audiocaptureclient()
                .context("failed to obtain Device Loopback IAudioCaptureClient")?;
            client
                .start_stream()
                .with_context(|| format!("failed to start Device Loopback stream on {dev_name:?}"))?;

            let info = LoopbackInitSuccess {
                sample_rate: pcm_fmt.sample_rate,
                channels: pcm_fmt.channels,
                endpoint_name: dev_name,
                endpoint_id: dev_id,
            };

            Ok((client, h_event, capture_client, pcm_fmt, info, keepalive))
        }
    }
}

struct MicInitSuccess {
    device_name: String,
    device_id: String,
    sample_rate: u32,
    channels: u16,
}

/// Native WASAPI microphone capture that strictly NEVER passes `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM`
/// (avoiding the Win11 24H2/25H2 -82 dB silent attenuation bug on communication headsets/mics).
/// Captures in native `GetMixFormat()` and relies on `AudioMixerHandle` (`rubato`) for resampling.
pub struct WindowsMicCapture {
    pub device_name: String,
    pub device_id: String,
    pub sample_rate: u32,
    pub channels: u16,
    pub metrics: Arc<TrackMetrics>,
    invalidated: Arc<AtomicBool>,
    stop_flag: Arc<AtomicBool>,
    handle: Option<JoinHandle<()>>,
}

impl WindowsMicCapture {
    pub fn start(
        producer: SampleProducer,
        armed: Arc<AtomicBool>,
        preferred_endpoint_id: Option<String>,
    ) -> Result<Self> {
        Self::start_with_shared(
            producer,
            armed,
            preferred_endpoint_id,
            Arc::new(TrackMetrics::new()),
        )
    }

    pub fn start_with_shared(
        producer: SampleProducer,
        armed: Arc<AtomicBool>,
        preferred_endpoint_id: Option<String>,
        metrics: Arc<TrackMetrics>,
    ) -> Result<Self> {
        let metrics_bg = Arc::clone(&metrics);
        let stop_flag = Arc::new(AtomicBool::new(false));
        let stop_bg = Arc::clone(&stop_flag);
        let invalidated = Arc::new(AtomicBool::new(false));
        let invalidated_bg = Arc::clone(&invalidated);
        let (ready_tx, ready_rx) = mpsc::sync_channel::<Result<MicInitSuccess>>(1);

        let handle = thread::Builder::new()
            .name("heard-win-mic".to_owned())
            .spawn(move || {
                let mut producer = producer;
                let init = (|| -> Result<(AudioClient, wasapi::Handle, wasapi::AudioCaptureClient, NativePcmFormat, MicInitSuccess)> {
                    ensure_com_initialized()?;
                    let (mut client, dev_id, dev_name) = match preferred_endpoint_id.as_deref() {
                        None => match AudioClient::new_default_device_client(Direction::Capture) {
                            Ok(auto_client) => (
                                auto_client,
                                String::new(),
                                "<default-auto-routed-mic>".to_owned(),
                            ),
                            Err(_) => {
                                let enumerator = DeviceEnumerator::new().context(
                                    "failed to create WASAPI DeviceEnumerator for microphone",
                                )?;
                                let (device, dev_id, dev_name) = open_device_by_id_or_default(
                                    &enumerator,
                                    Direction::Capture,
                                    None,
                                )?;
                                let client = device.get_iaudioclient().map_err(|err| {
                                    map_mic_wasapi_error(
                                        err,
                                        format!("failed to get IAudioClient for mic {dev_name:?}"),
                                    )
                                })?;
                                (client, dev_id, dev_name)
                            }
                        },
                        Some(id) => {
                            let enumerator = DeviceEnumerator::new().context(
                                "failed to create WASAPI DeviceEnumerator for microphone",
                            )?;
                            let (device, dev_id, dev_name) = open_device_by_id_or_default(
                                &enumerator,
                                Direction::Capture,
                                Some(id),
                            )?;
                            let client = device.get_iaudioclient().map_err(|err| {
                                map_mic_wasapi_error(
                                    err,
                                    format!("failed to get IAudioClient for mic {dev_name:?}"),
                                )
                            })?;
                            (client, dev_id, dev_name)
                        }
                    };
                    let mix_format = client.get_mixformat().map_err(|err| {
                        map_mic_wasapi_error(err, format!("get_mixformat failed for mic {dev_name:?}"))
                    })?;
                    let pcm_fmt = NativePcmFormat::from_waveformat(&mix_format)?;
                    let (default_period, _min_period) =
                        client.get_device_period().map_err(|err| {
                            map_mic_wasapi_error(
                                err,
                                format!("get_device_period failed for mic {dev_name:?}"),
                            )
                        })?;

                    // RED LINE #2: NEVER set AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM on microphone!
                    client
                        .initialize_client(
                            &mix_format,
                            Direction::Capture,
                            StreamMode::EventsShared {
                                autoconvert: false,
                                buffer_duration_hns: default_period,
                            },
                            None,
                        )
                        .map_err(|err| {
                            map_mic_wasapi_error(
                                err,
                                format!("failed to initialize raw WASAPI mic {dev_name:?}"),
                            )
                        })?;

                    let h_event = client.set_get_eventhandle().map_err(|err| {
                        map_mic_wasapi_error(err, "failed to set mic event handle")
                    })?;
                    let capture_client = client.get_audiocaptureclient().map_err(|err| {
                        map_mic_wasapi_error(err, "failed to obtain mic IAudioCaptureClient")
                    })?;
                    client.start_stream().map_err(|err| {
                        map_mic_wasapi_error(
                            err,
                            format!("failed to start mic stream on {dev_name:?}"),
                        )
                    })?;

                    Ok((
                        client,
                        h_event,
                        capture_client,
                        pcm_fmt,
                        MicInitSuccess {
                            device_name: dev_name,
                            device_id: dev_id,
                            sample_rate: pcm_fmt.sample_rate,
                            channels: pcm_fmt.channels,
                        },
                    ))
                })();

                let (client, h_event, capture_client, pcm_fmt, info) = match init {
                    Ok(bundle) => bundle,
                    Err(err) => {
                        let _ = ready_tx.send(Err(err));
                        return;
                    }
                };

                let _ = ready_tx.send(Ok(info));

                let mut scratch_bytes: Vec<u8> = Vec::with_capacity(pcm_fmt.bytes_per_frame * 2048);

                'mic: while !stop_bg.load(Ordering::Acquire) {
                    let _ = h_event.wait_for_event(EVENT_WAIT_TIMEOUT_MS);
                    if stop_bg.load(Ordering::Acquire) {
                        break;
                    }

                    loop {
                        let next_frames = match capture_client.get_next_packet_size() {
                            Ok(Some(n)) => n,
                            Ok(None) => 0,
                            Err(err) => {
                                eprintln!(
                                    "wasapi: mic GetNextPacketSize failed ({err}); marking invalidated for rebuild"
                                );
                                invalidated_bg.store(true, Ordering::Release);
                                break 'mic;
                            }
                        };
                        if next_frames == 0 {
                            break;
                        }
                        let needed_bytes =
                            (next_frames as usize).saturating_mul(pcm_fmt.bytes_per_frame);
                        if scratch_bytes.len() < needed_bytes {
                            scratch_bytes.resize(needed_bytes, 0);
                        }
                        match capture_client.read_from_device(&mut scratch_bytes[..needed_bytes]) {
                            Ok((frames_read, buf_info)) => {
                                if frames_read == 0 {
                                    break;
                                }
                                push_wasapi_packet_to_ring(
                                    WasapiPacketView {
                                        raw_bytes: &scratch_bytes[..needed_bytes],
                                        frames: frames_read as usize,
                                        fmt: pcm_fmt,
                                        silent_flag: buf_info.flags.silent,
                                        pad_silence_frames: 0,
                                    },
                                    &mut producer,
                                    &metrics_bg,
                                    &armed,
                                );
                            }
                            Err(err) => {
                                eprintln!(
                                    "wasapi: mic read_from_device failed ({err}); marking invalidated for rebuild"
                                );
                                invalidated_bg.store(true, Ordering::Release);
                                break 'mic;
                            }
                        }
                    }
                }

                let _ = client.stop_stream();
            })
            .context("failed to spawn Windows microphone capture thread")?;

        match ready_rx.recv() {
            Ok(Ok(info)) => Ok(Self {
                device_name: info.device_name,
                device_id: info.device_id,
                sample_rate: info.sample_rate,
                channels: info.channels,
                metrics,
                invalidated,
                stop_flag,
                handle: Some(handle),
            }),
            Ok(Err(err)) => {
                let _ = handle.join();
                Err(err)
            }
            Err(_) => {
                let _ = handle.join();
                bail!("Windows microphone thread terminated before signaling readiness")
            }
        }
    }

    pub fn is_invalidated(&self) -> bool {
        self.invalidated.load(Ordering::Acquire)
    }
}

impl Drop for WindowsMicCapture {
    fn drop(&mut self) {
        self.stop_flag.store(true, Ordering::Release);
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}
