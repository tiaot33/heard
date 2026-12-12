use crate::capture::{SampleProducer, TrackMetrics};
use anyhow::{Context, Result, anyhow};
use cidre::{
    cat, cf,
    core_audio::{
        AggregateDevice, Device, Obj, Process, System, TapDesc, TapGuard, TapMuteBehavior,
        aggregate_device_keys as agg_keys, hardware::sub_tap_keys,
    },
    ns, os,
};
use ringbuf::traits::Producer;
use std::ffi::c_void;
use std::ptr::NonNull;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Instant;

const SCRATCH_LEN: usize = 512;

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

#[derive(Debug, Clone, Copy)]
enum TapSampleEncoding {
    Float32,
    Int16,
    Int32,
}

struct TapCallbackContext {
    producer: SampleProducer,
    metrics: Arc<TrackMetrics>,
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

pub struct MacosTapCapture {
    agg_device: Option<AggregateDevice>,
    proc_id: Option<RawIoProcId>,
    started: bool,
    ctx_ptr: *mut TapCallbackContext,
    tap_guard: Option<TapGuard>,
    pub sample_rate: u32,
    pub channels: u16,
    pub output_device_uid: String,
    pub metrics: Arc<TrackMetrics>,
}

impl MacosTapCapture {
    pub fn start(producer: SampleProducer, armed: Arc<AtomicBool>) -> Result<Self> {
        let output_device = System::default_output_device()
            .map_err(|status| anyhow!("failed to get default CoreAudio output device: {status:?}"))?;
        let output_uid = output_device
            .uid()
            .map_err(|status| anyhow!("failed to get default output device UID: {status:?}"))?;
        let output_device_uid = output_uid.to_string();

        let excluded_processes = build_self_exclude_list();
        let mut tap_desc =
            TapDesc::with_stereo_global_tap_excluding_processes(&excluded_processes);
        debug_assert!(
            tap_desc.is_exclusive(),
            "stereoGlobalTapButExcludeProcesses must keep isExclusive = true"
        );
        tap_desc.set_mute_behavior(TapMuteBehavior::Unmuted);
        tap_desc.set_private(true);

        let tap_guard = tap_desc
            .create_process_tap()
            .map_err(|status| anyhow!("AudioHardwareCreateProcessTap failed: {status:?}"))?;
        let tap_uid = tap_guard
            .uid()
            .map_err(|status| anyhow!("failed to read tap UID: {status:?}"))?;

        let tap_asbd = tap_guard
            .asbd()
            .map_err(|status| anyhow!("failed to read kAudioTapPropertyFormat: {status:?}"))?;

        // Meetily topology: omit `sub_device_list` completely (only `main_sub_device`
        // + `tap_list`), and set `tap_auto_start = false` so the IOProc fires at a
        // steady cadence with zero frames during silence instead of stalling.
        let sub_tap_dict = cf::DictionaryOf::with_keys_values(
            &[sub_tap_keys::uid(), sub_tap_keys::drift_compensation()],
            &[
                tap_uid.as_type_ref(),
                cf::Boolean::value_true().as_type_ref(),
            ],
        );
        let tap_array = cf::ArrayOf::from_slice(&[sub_tap_dict.as_ref()]);

        let agg_uid = cf::Uuid::new().to_cf_string();
        let agg_name = cf::str!(c"heard-recorder-tap");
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

        let agg_device = AggregateDevice::with_desc(&agg_desc)
            .map_err(|status| anyhow!("AudioHardwareCreateAggregateDevice failed: {status:?}"))?;

        // Prefer the Aggregate Device's nominal sample rate rather than blindly
        // trusting `kAudioTapPropertyFormat`, which can misreport rates on Bluetooth HFP.
        let sample_rate = agg_device
            .nominal_sample_rate()
            .ok()
            .filter(|&sr| sr > 0.0)
            .or_else(|| (tap_asbd.sample_rate > 0.0).then_some(tap_asbd.sample_rate))
            .or_else(|| output_device.nominal_sample_rate().ok().filter(|&sr| sr > 0.0))
            .context("unable to determine CoreAudio Tap sample rate")?
            .round() as u32;

        let encoding = resolve_encoding(&tap_asbd)?;
        let channels = tap_asbd.channels_per_frame.max(1) as u16;

        let metrics = Arc::new(TrackMetrics::new());
        let ctx = Box::new(TapCallbackContext {
            producer,
            metrics: Arc::clone(&metrics),
            encoding,
            armed,
        });
        let ctx_ptr = Box::into_raw(ctx);

        let mut proc_id = None;
        let create_status = unsafe {
            AudioDeviceCreateIOProcID(
                agg_device.0,
                tap_io_proc,
                ctx_ptr.cast::<c_void>(),
                &mut proc_id,
            )
        };
        if let Err(err) = create_status.result() {
            unsafe { drop(Box::from_raw(ctx_ptr)) };
            return Err(anyhow!("AudioDeviceCreateIOProcID failed: {err:?}"));
        }
        let proc_id = proc_id.context("AudioDeviceCreateIOProcID returned null IOProcID")?;

        let dev_obj = Device(agg_device.0);
        let mut guard = Self {
            agg_device: Some(agg_device),
            proc_id: Some(proc_id),
            started: false,
            ctx_ptr,
            tap_guard: Some(tap_guard),
            sample_rate,
            channels,
            output_device_uid,
            metrics,
        };

        let start_status = unsafe { AudioDeviceStart(dev_obj, Some(proc_id)) };
        if let Err(err) = start_status.result() {
            return Err(anyhow!(
                "AudioDeviceStart failed on Tap aggregate device: {err:?}"
            ));
        }
        guard.started = true;

        Ok(guard)
    }
}

impl Drop for MacosTapCapture {
    fn drop(&mut self) {
        let mut teardown_ok = self.proc_id.is_none();
        if let Some(agg) = self.agg_device.as_ref() {
            let dev_obj = Device(agg.0);
            if let Some(proc_id) = self.proc_id.take() {
                let stop_ok = if self.started {
                    self.started = false;
                    let stop_status = unsafe { AudioDeviceStop(dev_obj, Some(proc_id)) };
                    stop_status == os::Status::NO_ERR
                } else {
                    true
                };
                let destroy_status = unsafe { AudioDeviceDestroyIOProcID(dev_obj, proc_id) };
                teardown_ok = stop_ok && destroy_status == os::Status::NO_ERR;
            }
        }

        if teardown_ok && !self.ctx_ptr.is_null() {
            unsafe { drop(Box::from_raw(self.ctx_ptr)) };
            self.ctx_ptr = std::ptr::null_mut();
        }

        self.agg_device.take();
        self.tap_guard.take();
    }
}

fn build_self_exclude_list() -> cidre::arc::R<ns::Array<ns::Number>> {
    let pid = std::process::id() as i32;
    if let Ok(proc_obj) = Process::with_pid(pid)
        && proc_obj.0 != Obj::UNKNOWN
    {
        let num = ns::Number::with_u32(proc_obj.0.0);
        return ns::Array::from_slice(&[num.as_ref()]);
    }
    ns::Array::new()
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

/// Hard real-time CoreAudio IOProc callback.
///
/// Strictly forbids heap allocation, disk I/O, and blocking locks.
extern "C" fn tap_io_proc(
    _device: Device,
    _now: *const cat::AudioTimeStamp,
    input_data: *const AudioBufferListHeader,
    _input_time: *const cat::AudioTimeStamp,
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
    let num_buffers = unsafe { (*input_data).number_buffers as usize };
    if num_buffers == 0 {
        ctx.metrics
            .record_callback(0, 0, 0, start.elapsed().as_micros() as u64);
        return os::Status::NO_ERR;
    }

    let bufs_ptr = unsafe { std::ptr::addr_of!((*input_data).buffers).cast::<cat::AudioBuf>() };
    let bufs = unsafe { std::slice::from_raw_parts(bufs_ptr, num_buffers) };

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
                let sample = match encoding {
                    TapSampleEncoding::Float32 => unsafe {
                        *buf.data.cast::<f32>().add(sample_idx)
                    },
                    TapSampleEncoding::Int16 => {
                        let s = unsafe { *buf.data.cast::<i16>().add(sample_idx) };
                        f32::from(s) / 32768.0
                    }
                    TapSampleEncoding::Int32 => {
                        let s = unsafe { *buf.data.cast::<i32>().add(sample_idx) };
                        (s as f64 / 2_147_483_648.0) as f32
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
}
