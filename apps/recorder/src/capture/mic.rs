use crate::capture::{SampleProducer, TrackMetrics};
use anyhow::{Context, Result, bail};
use cpal::traits::{DeviceTrait, HostTrait, StreamTrait};
use cpal::{SampleFormat, Stream, StreamConfig};
use ringbuf::traits::Producer;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Instant;

const SCRATCH_LEN: usize = 512;

pub struct MicCapture {
    _stream: Stream,
    pub device_name: String,
    pub sample_rate: u32,
    pub channels: u16,
    pub metrics: Arc<TrackMetrics>,
}

#[derive(Debug, Clone)]
pub struct DeviceSummary {
    pub name: String,
    pub sample_rate: Option<u32>,
    pub channels: Option<u16>,
    pub sample_format: Option<String>,
    pub is_default: bool,
}

#[derive(Debug, Clone)]
pub struct HostDevicesReport {
    pub inputs: Vec<DeviceSummary>,
    pub outputs: Vec<DeviceSummary>,
}

pub fn list_host_devices() -> Result<HostDevicesReport> {
    let host = cpal::default_host();
    let default_in_name = host
        .default_input_device()
        .and_then(|d| d.description().ok().map(|desc| desc.name().to_owned()));
    let default_out_name = host
        .default_output_device()
        .and_then(|d| d.description().ok().map(|desc| desc.name().to_owned()));

    let mut inputs = Vec::new();
    if let Ok(devs) = host.input_devices() {
        for dev in devs {
            let name = dev
                .description()
                .map(|d| d.name().to_owned())
                .unwrap_or_else(|_| "<unknown>".to_owned());
            let cfg = dev.default_input_config().ok();
            let is_default = default_in_name.as_deref() == Some(name.as_str());
            inputs.push(DeviceSummary {
                name,
                sample_rate: cfg.as_ref().map(|c| c.sample_rate()),
                channels: cfg.as_ref().map(|c| c.channels()),
                sample_format: cfg.as_ref().map(|c| format!("{:?}", c.sample_format())),
                is_default,
            });
        }
    }

    let mut outputs = Vec::new();
    if let Ok(devs) = host.output_devices() {
        for dev in devs {
            let name = dev
                .description()
                .map(|d| d.name().to_owned())
                .unwrap_or_else(|_| "<unknown>".to_owned());
            let cfg = dev.default_output_config().ok();
            let is_default = default_out_name.as_deref() == Some(name.as_str());
            outputs.push(DeviceSummary {
                name,
                sample_rate: cfg.as_ref().map(|c| c.sample_rate()),
                channels: cfg.as_ref().map(|c| c.channels()),
                sample_format: cfg.as_ref().map(|c| format!("{:?}", c.sample_format())),
                is_default,
            });
        }
    }

    Ok(HostDevicesReport { inputs, outputs })
}

impl MicCapture {
    pub fn start(mut producer: SampleProducer, armed: Arc<AtomicBool>) -> Result<Self> {
        let host = cpal::default_host();
        let device = host
            .default_input_device()
            .context("no default input audio device found")?;
        let device_name = device
            .description()
            .map(|d| d.name().to_owned())
            .unwrap_or_else(|_| "<unknown-mic>".to_owned());
        let supported = device
            .default_input_config()
            .with_context(|| format!("failed to query default input config for {device_name}"))?;

        let sample_format = supported.sample_format();
        let channels = supported.channels();
        let sample_rate = supported.sample_rate();
        let config: StreamConfig = supported.into();
        let metrics = Arc::new(TrackMetrics::new());

        let stream = match sample_format {
            SampleFormat::F32 => {
                let metrics_cb = Arc::clone(&metrics);
                let ch = usize::from(channels.max(1));
                device.build_input_stream(
                    config,
                    move |data: &[f32], _| {
                        push_interleaved_to_ring(
                            data,
                            ch,
                            |s| s,
                            &mut producer,
                            &metrics_cb,
                            &armed,
                        );
                    },
                    |_err| {},
                    None,
                )
            }
            SampleFormat::I16 => {
                let metrics_cb = Arc::clone(&metrics);
                let ch = usize::from(channels.max(1));
                device.build_input_stream(
                    config,
                    move |data: &[i16], _| {
                        push_interleaved_to_ring(
                            data,
                            ch,
                            |s| f32::from(s) / 32768.0,
                            &mut producer,
                            &metrics_cb,
                            &armed,
                        );
                    },
                    |_err| {},
                    None,
                )
            }
            SampleFormat::I32 => {
                let metrics_cb = Arc::clone(&metrics);
                let ch = usize::from(channels.max(1));
                device.build_input_stream(
                    config,
                    move |data: &[i32], _| {
                        push_interleaved_to_ring(
                            data,
                            ch,
                            |s| (s as f64 / 2_147_483_648.0) as f32,
                            &mut producer,
                            &metrics_cb,
                            &armed,
                        );
                    },
                    |_err| {},
                    None,
                )
            }
            SampleFormat::U16 => {
                let metrics_cb = Arc::clone(&metrics);
                let ch = usize::from(channels.max(1));
                device.build_input_stream(
                    config,
                    move |data: &[u16], _| {
                        push_interleaved_to_ring(
                            data,
                            ch,
                            |s| (f32::from(s) - 32768.0) / 32768.0,
                            &mut producer,
                            &metrics_cb,
                            &armed,
                        );
                    },
                    |_err| {},
                    None,
                )
            }
            other => bail!("unsupported microphone sample format: {other:?}"),
        }
        .with_context(|| format!("failed to build input stream for {device_name}"))?;

        stream
            .play()
            .with_context(|| format!("failed to start microphone stream for {device_name}"))?;

        Ok(Self {
            _stream: stream,
            device_name,
            sample_rate,
            channels,
            metrics,
        })
    }
}

#[inline]
fn push_interleaved_to_ring<T: Copy, F: Fn(T) -> f32>(
    data: &[T],
    channels: usize,
    to_f32: F,
    producer: &mut SampleProducer,
    metrics: &TrackMetrics,
    armed: &AtomicBool,
) {
    if !armed.load(Ordering::Acquire) {
        return;
    }

    let start = Instant::now();
    let mut scratch = [0.0f32; SCRATCH_LEN];
    let mut scratch_len = 0usize;
    let mut pushed = 0usize;
    let mut dropped = 0usize;
    let mut nonzero = 0usize;
    let mut peak = 0.0f32;
    let mut sum_sq = 0.0f32;
    let mut frame_count = 0usize;

    let inv_ch = 1.0 / (channels as f32);
    for frame in data.chunks_exact(channels) {
        let mono = if channels == 1 {
            to_f32(frame[0])
        } else {
            let mut sum = 0.0f32;
            for &sample in frame {
                sum += to_f32(sample);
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
        frame_count += 1;
        scratch[scratch_len] = mono;
        scratch_len += 1;

        if scratch_len == SCRATCH_LEN {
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

    let rms = if frame_count > 0 {
        (sum_sq / (frame_count as f32)).sqrt()
    } else {
        0.0
    };
    let elapsed_us = start.elapsed().as_micros() as u64;
    metrics.record_callback_with_level(pushed, dropped, nonzero, peak, rms, elapsed_us);
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::capture::create_ring_buffer;
    use ringbuf::traits::Consumer;

    #[test]
    fn armed_gate_ignores_frames_while_disarmed_and_pushes_when_armed() {
        let (mut producer, mut consumer) = create_ring_buffer(64);
        let metrics = TrackMetrics::new();
        let armed = AtomicBool::new(false);

        push_interleaved_to_ring(
            &[0.5f32, -0.5, 0.25, 0.75],
            2,
            |s| s,
            &mut producer,
            &metrics,
            &armed,
        );

        let mut out = [0.0f32; 16];
        assert_eq!(consumer.pop_slice(&mut out), 0);
        let disarmed_snap = metrics.snapshot();
        assert_eq!(disarmed_snap.callbacks, 0);
        assert_eq!(disarmed_snap.samples_pushed, 0);
        assert_eq!(disarmed_snap.samples_dropped, 0);
        assert_eq!(disarmed_snap.nonzero_samples, 0);

        armed.store(true, Ordering::Release);
        push_interleaved_to_ring(
            &[0.5f32, 0.25, -0.5, 0.5, 0.0, 0.0],
            2,
            |s| s,
            &mut producer,
            &metrics,
            &armed,
        );

        let popped = consumer.pop_slice(&mut out);
        assert_eq!(popped, 3);
        assert!((out[0] - 0.375).abs() < 1e-6);
        assert!((out[1] - 0.0).abs() < 1e-6);
        assert!((out[2] - 0.0).abs() < 1e-6);

        let armed_snap = metrics.snapshot();
        assert_eq!(armed_snap.callbacks, 1);
        assert_eq!(armed_snap.samples_pushed, 3);
        assert_eq!(armed_snap.samples_dropped, 0);
        assert_eq!(armed_snap.nonzero_samples, 1);

        armed.store(false, Ordering::Release);
        push_interleaved_to_ring(&[0.8f32, 0.8], 2, |s| s, &mut producer, &metrics, &armed);

        assert_eq!(consumer.pop_slice(&mut out), 0);
        let stopped_snap = metrics.snapshot();
        assert_eq!(stopped_snap.callbacks, 1);
        assert_eq!(stopped_snap.samples_pushed, 3);
        assert_eq!(stopped_snap.nonzero_samples, 1);
    }
}
