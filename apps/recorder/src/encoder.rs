use crate::capture::resampler::MonoResampler;
use crate::cli::AudioCodec;
use crate::meta::hex_encode_lower;
use anyhow::{Context, Result, bail};
use ogg::reading::PacketReader;
use ogg::writing::{PacketWriteEndInfo, PacketWriter};
use opus1::multistream::MultistreamEncoder;
use opus1::{Application, Bitrate, ForcedMode, SampleRate};
use sha2::{Digest, Sha256};
use std::collections::VecDeque;
use std::fs::File;
use std::io::{self, BufReader, Write};
use std::num::NonZeroU32;
use std::path::Path;

pub const DEFAULT_OPUS_BITRATE_BPS: u32 = 48_000;
pub const OPUS_GRANULE_RATE_HZ: u32 = 48_000;
pub const AUDIO_FILE_WAV: &str = "audio.wav";
pub const AUDIO_FILE_OGG: &str = "audio.ogg";
pub const CODEC_WAV: &str = "wav";
pub const CODEC_OGG_OPUS: &str = "ogg_opus";

const OPUS_FRAME_MS: u32 = 20;
const OPUS_CHANNEL_COUNT: usize = 2;
const OPUS_STREAM_COUNT: usize = 2;
const OPUS_COUPLED_STREAMS: usize = 0;
const OPUS_MAPPING_FAMILY_VORBIS: u8 = 1;
const OPUS_CHANNEL_MAPPING_STEREO: [u8; 2] = [0, 1];
const OPUS_MAX_PACKET_BYTES: usize = 4_000;
const OGG_PACKETS_PER_PAGE: u64 = 50; // 1.0 s per Ogg page (~4-6 KB) for fast HTTP Range seeking
const OGG_STREAM_SERIAL: u32 = 0x4845_4152; // "HEAR"
const OPUS_VENDOR_STRING: &str = "heard-recorder";

pub fn audio_file_name(codec: AudioCodec) -> &'static str {
    match codec {
        AudioCodec::Wav => AUDIO_FILE_WAV,
        AudioCodec::OggOpus => AUDIO_FILE_OGG,
    }
}

pub fn audio_file_name_for_meta_codec(codec: Option<&str>) -> &'static str {
    match codec {
        Some(CODEC_OGG_OPUS) | Some("opus") => AUDIO_FILE_OGG,
        _ => AUDIO_FILE_WAV,
    }
}

pub fn audio_upload_part_metadata(path: &Path) -> (&'static str, &'static str) {
    match path
        .extension()
        .and_then(|ext| ext.to_str())
        .map(str::to_ascii_lowercase)
        .as_deref()
    {
        Some("ogg") | Some("opus") => (AUDIO_FILE_OGG, "audio/ogg"),
        _ => (AUDIO_FILE_WAV, "audio/wav"),
    }
}

pub struct HashingWriter<W: Write> {
    inner: W,
    hasher: Sha256,
    bytes_written: u64,
}

impl<W: Write> HashingWriter<W> {
    pub fn new(inner: W) -> Self {
        Self {
            inner,
            hasher: Sha256::new(),
            bytes_written: 0,
        }
    }

    pub fn bytes_written(&self) -> u64 {
        self.bytes_written
    }

    pub fn into_inner_and_sha256(mut self) -> io::Result<(W, String)> {
        self.inner.flush()?;
        let sha256 = hex_encode_lower(&self.hasher.finalize());
        Ok((self.inner, sha256))
    }
}

impl<W: Write> Write for HashingWriter<W> {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        let n = self.inner.write(buf)?;
        self.hasher.update(&buf[..n]);
        self.bytes_written += n as u64;
        Ok(n)
    }

    fn flush(&mut self) -> io::Result<()> {
        self.inner.flush()
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct OggOpusFinishStats {
    pub input_frames: u64,
    pub encoded_frames: u64,
    pub encoder_sample_rate_hz: u32,
    pub packets_written: u64,
    pub pre_skip_48k: u16,
    pub final_granule: u64,
}

struct DualChannelResampler {
    left: MonoResampler,
    right: MonoResampler,
    left_in: Vec<f32>,
    right_in: Vec<f32>,
    left_out: VecDeque<f32>,
    right_out: VecDeque<f32>,
}

impl DualChannelResampler {
    fn new(in_rate_hz: u32, out_rate_hz: u32) -> Result<Self> {
        Ok(Self {
            left: MonoResampler::new(f64::from(in_rate_hz), f64::from(out_rate_hz))?,
            right: MonoResampler::new(f64::from(in_rate_hz), f64::from(out_rate_hz))?,
            left_in: Vec::with_capacity(2048),
            right_in: Vec::with_capacity(2048),
            left_out: VecDeque::with_capacity(4096),
            right_out: VecDeque::with_capacity(4096),
        })
    }

    fn push_interleaved_i16(&mut self, interleaved: &[i16], out_interleaved: &mut Vec<i16>) {
        self.left_in.clear();
        self.right_in.clear();
        for frame in interleaved.as_chunks::<2>().0 {
            self.left_in.push(f32::from(frame[0]) / 32768.0);
            self.right_in.push(f32::from(frame[1]) / 32768.0);
        }
        self.left.push(&self.left_in, &mut self.left_out);
        self.right.push(&self.right_in, &mut self.right_out);
        self.drain_pairs(out_interleaved);
    }

    fn flush(&mut self, out_interleaved: &mut Vec<i16>) {
        self.left.flush(&mut self.left_out);
        self.right.flush(&mut self.right_out);
        self.drain_pairs(out_interleaved);
    }

    fn drain_pairs(&mut self, out_interleaved: &mut Vec<i16>) {
        let count = self.left_out.len().min(self.right_out.len());
        out_interleaved.reserve(count * 2);
        for _ in 0..count {
            let l = self.left_out.pop_front().unwrap_or(0.0);
            let r = self.right_out.pop_front().unwrap_or(0.0);
            out_interleaved.push(f32_to_i16(l));
            out_interleaved.push(f32_to_i16(r));
        }
    }
}

#[inline]
fn f32_to_i16(sample: f32) -> i16 {
    (sample.clamp(-1.0, 1.0) * 32767.0).round() as i16
}

fn native_opus_sample_rate(rate_hz: u32) -> Option<SampleRate> {
    match rate_hz {
        8_000 => Some(SampleRate::Hz8000),
        12_000 => Some(SampleRate::Hz12000),
        16_000 => Some(SampleRate::Hz16000),
        24_000 => Some(SampleRate::Hz24000),
        48_000 => Some(SampleRate::Hz48000),
        _ => None,
    }
}

/// Builds an RFC 7845 OpusHead packet for uncoupled dual-mono stereo using Vorbis
/// channel mapping family 1 (`streams = 2, coupled = 0, mapping = [0, 1]`).
///
/// Using two independent mono Opus streams guarantees zero mathematical channel
/// crosstalk between left (`[我]`) and right (remote meeting audio) while keeping
/// standard Vorbis `stereo` channel layout for `ffmpeg` and browser `<audio>`.
fn build_opus_head_packet(input_sample_rate_hz: u32, pre_skip_48k: u16) -> Vec<u8> {
    let mut buf = Vec::with_capacity(19 + 2 + OPUS_CHANNEL_MAPPING_STEREO.len());
    buf.extend_from_slice(b"OpusHead");
    buf.push(1); // version
    buf.push(OPUS_CHANNEL_COUNT as u8);
    buf.extend_from_slice(&pre_skip_48k.to_le_bytes());
    buf.extend_from_slice(&input_sample_rate_hz.to_le_bytes());
    buf.extend_from_slice(&0i16.to_le_bytes()); // output gain (0 dB)
    buf.push(OPUS_MAPPING_FAMILY_VORBIS);
    buf.push(OPUS_STREAM_COUNT as u8);
    buf.push(OPUS_COUPLED_STREAMS as u8);
    buf.extend_from_slice(&OPUS_CHANNEL_MAPPING_STEREO);
    buf
}

fn build_opus_tags_packet(vendor: &str) -> Vec<u8> {
    let mut buf = Vec::with_capacity(16 + vendor.len());
    buf.extend_from_slice(b"OpusTags");
    buf.extend_from_slice(&(vendor.len() as u32).to_le_bytes());
    buf.extend_from_slice(vendor.as_bytes());
    buf.extend_from_slice(&0u32.to_le_bytes()); // 0 user comments
    buf
}

/// Streaming Ogg Opus encoder for stereo PCM16 dual-track recordings.
///
/// Encodes left and right channels as two independent uncoupled CELT mono Opus
/// streams inside a standard RFC 7845 Vorbis-stereo Ogg container (`mapping_family = 1`,
/// `streams = 2`, `coupled = 0`, `mapping = [0, 1]`). Keeps bounded O(1) memory
/// regardless of recording length.
pub struct OggOpusStreamEncoder<W: Write> {
    writer: PacketWriter<'static, W>,
    encoder: MultistreamEncoder,
    resampler: Option<DualChannelResampler>,
    resampled_scratch: Vec<i16>,
    encoder_sample_rate_hz: u32,
    frame_size: usize,
    frame_samples: usize,
    granule_ticks_per_sample: u32,
    pre_skip_enc_frames: usize,
    pre_skip_48k: u16,
    pending_pcm: Vec<i16>,
    packet_buf: Vec<u8>,
    leftover_byte_tail: [u8; 4],
    leftover_byte_len: usize,
    input_frames: u64,
    encoded_frames: u64,
    packets_written: u64,
    granule: u64,
}

impl<W: Write> OggOpusStreamEncoder<W> {
    pub fn new(writer: W, input_sample_rate_hz: u32, bitrate_bps: u32) -> Result<Self> {
        if input_sample_rate_hz < 8_000 {
            bail!(
                "input_sample_rate_hz must be >= 8000 for Ogg Opus encoding (got {input_sample_rate_hz})"
            );
        }
        let Some(nonzero_bitrate) = NonZeroU32::new(bitrate_bps) else {
            bail!("bitrate_bps must be > 0");
        };

        let (opus_rate, resampler) = match native_opus_sample_rate(input_sample_rate_hz) {
            Some(native) => (native, None),
            None => (
                SampleRate::Hz48000,
                Some(DualChannelResampler::new(
                    input_sample_rate_hz,
                    OPUS_GRANULE_RATE_HZ,
                )?),
            ),
        };
        let encoder_sample_rate_hz = opus_rate as u32;
        let granule_ticks_per_sample = OPUS_GRANULE_RATE_HZ / encoder_sample_rate_hz;
        let frame_size = (encoder_sample_rate_hz * OPUS_FRAME_MS / 1_000) as usize;
        let frame_samples = frame_size * OPUS_CHANNEL_COUNT;

        let mut encoder = MultistreamEncoder::new(
            opus_rate,
            OPUS_CHANNEL_COUNT,
            OPUS_STREAM_COUNT,
            OPUS_COUPLED_STREAMS,
            &OPUS_CHANNEL_MAPPING_STEREO,
            Application::Audio,
        )
        .map_err(|err| anyhow::anyhow!("failed to initialize Opus multistream encoder: {err}"))?;
        encoder.set_bitrate(Bitrate::BitsPerSecond(nonzero_bitrate));
        // Force CELT-only per uncoupled mono stream: guarantees zero inter-channel
        // crosstalk, high 16 kHz speech SNR, and avoids FFmpeg's native Opus SILK
        // LPC instability on narrow tonal segments.
        encoder.set_force_mode(Some(ForcedMode::CeltOnly));

        let pre_skip_enc_frames = encoder.lookahead();
        let pre_skip_48k_u32 = (pre_skip_enc_frames as u32)
            .checked_mul(granule_ticks_per_sample)
            .context("Opus pre-skip overflow")?;
        let pre_skip_48k =
            u16::try_from(pre_skip_48k_u32).context("Opus pre-skip exceeds u16 range")?;

        let mut packet_writer = PacketWriter::new(writer);
        packet_writer
            .write_packet(
                build_opus_head_packet(input_sample_rate_hz, pre_skip_48k),
                OGG_STREAM_SERIAL,
                PacketWriteEndInfo::EndPage,
                0,
            )
            .context("failed to write Ogg OpusHead header page")?;
        packet_writer
            .write_packet(
                build_opus_tags_packet(OPUS_VENDOR_STRING),
                OGG_STREAM_SERIAL,
                PacketWriteEndInfo::EndPage,
                0,
            )
            .context("failed to write Ogg OpusTags header page")?;

        Ok(Self {
            writer: packet_writer,
            encoder,
            resampler,
            resampled_scratch: Vec::new(),
            encoder_sample_rate_hz,
            frame_size,
            frame_samples,
            granule_ticks_per_sample,
            pre_skip_enc_frames,
            pre_skip_48k,
            pending_pcm: Vec::with_capacity(frame_samples * 2),
            packet_buf: vec![0u8; OPUS_MAX_PACKET_BYTES],
            leftover_byte_tail: [0u8; 4],
            leftover_byte_len: 0,
            input_frames: 0,
            encoded_frames: 0,
            packets_written: 0,
            granule: 0,
        })
    }

    pub fn write_pcm16_le_bytes(&mut self, mut bytes: &[u8]) -> Result<()> {
        if self.leftover_byte_len > 0 {
            let need = 4 - self.leftover_byte_len;
            let take = need.min(bytes.len());
            self.leftover_byte_tail[self.leftover_byte_len..self.leftover_byte_len + take]
                .copy_from_slice(&bytes[..take]);
            self.leftover_byte_len += take;
            bytes = &bytes[take..];
            if self.leftover_byte_len == 4 {
                let l = i16::from_le_bytes([
                    self.leftover_byte_tail[0],
                    self.leftover_byte_tail[1],
                ]);
                let r = i16::from_le_bytes([
                    self.leftover_byte_tail[2],
                    self.leftover_byte_tail[3],
                ]);
                self.leftover_byte_len = 0;
                self.write_interleaved_i16(&[l, r])?;
            }
        }

        let aligned_len = (bytes.len() / 4) * 4;
        if aligned_len > 0 {
            const DECODE_CHUNK_FRAMES: usize = 1024;
            let mut pcm_chunk = [0i16; DECODE_CHUNK_FRAMES * 2];
            for block in bytes[..aligned_len].chunks(DECODE_CHUNK_FRAMES * 4) {
                let mut out_idx = 0;
                for frame_bytes in block.as_chunks::<4>().0 {
                    pcm_chunk[out_idx] = i16::from_le_bytes([frame_bytes[0], frame_bytes[1]]);
                    pcm_chunk[out_idx + 1] = i16::from_le_bytes([frame_bytes[2], frame_bytes[3]]);
                    out_idx += 2;
                }
                self.write_interleaved_i16(&pcm_chunk[..out_idx])?;
            }
        }

        let rem = &bytes[aligned_len..];
        if !rem.is_empty() {
            self.leftover_byte_tail[..rem.len()].copy_from_slice(rem);
            self.leftover_byte_len = rem.len();
        }
        Ok(())
    }

    pub fn write_interleaved_i16(&mut self, interleaved: &[i16]) -> Result<()> {
        if !interleaved.len().is_multiple_of(OPUS_CHANNEL_COUNT) {
            bail!(
                "stereo interleaved PCM slice length must be even (got {})",
                interleaved.len()
            );
        }
        if interleaved.is_empty() {
            return Ok(());
        }
        self.input_frames += (interleaved.len() / OPUS_CHANNEL_COUNT) as u64;

        if let Some(ref mut resampler) = self.resampler {
            self.resampled_scratch.clear();
            resampler.push_interleaved_i16(interleaved, &mut self.resampled_scratch);
            if !self.resampled_scratch.is_empty() {
                self.encoded_frames +=
                    (self.resampled_scratch.len() / OPUS_CHANNEL_COUNT) as u64;
                let drained = std::mem::take(&mut self.resampled_scratch);
                let res = self.push_encoder_pcm(&drained);
                self.resampled_scratch = drained;
                res?;
            }
        } else {
            self.encoded_frames += (interleaved.len() / OPUS_CHANNEL_COUNT) as u64;
            self.push_encoder_pcm(interleaved)?;
        }
        Ok(())
    }

    fn push_encoder_pcm(&mut self, interleaved: &[i16]) -> Result<()> {
        let mut offset = 0usize;
        if !self.pending_pcm.is_empty() {
            let need = self.frame_samples.saturating_sub(self.pending_pcm.len());
            let take = need.min(interleaved.len());
            self.pending_pcm.extend_from_slice(&interleaved[..take]);
            offset += take;
            if self.pending_pcm.len() == self.frame_samples {
                let frame = std::mem::take(&mut self.pending_pcm);
                let res = self.encode_and_write_normal_frame(&frame);
                self.pending_pcm = frame;
                self.pending_pcm.clear();
                res?;
            }
        }

        while interleaved.len().saturating_sub(offset) >= self.frame_samples {
            let frame = &interleaved[offset..offset + self.frame_samples];
            self.encode_and_write_normal_frame(frame)?;
            offset += self.frame_samples;
        }

        if offset < interleaved.len() {
            self.pending_pcm.extend_from_slice(&interleaved[offset..]);
        }
        Ok(())
    }

    fn encode_and_write_normal_frame(&mut self, frame: &[i16]) -> Result<()> {
        let n = self
            .encoder
            .encode_i16(frame, self.frame_size, &mut self.packet_buf)
            .map_err(|err| anyhow::anyhow!("Opus frame encode failed: {err}"))?;
        let step_48k = (self.frame_size as u64) * u64::from(self.granule_ticks_per_sample);
        self.granule = self.granule.saturating_add(step_48k);
        self.packets_written += 1;
        let end_info = if self.packets_written.is_multiple_of(OGG_PACKETS_PER_PAGE) {
            PacketWriteEndInfo::EndPage
        } else {
            PacketWriteEndInfo::NormalPacket
        };
        self.writer
            .write_packet(
                self.packet_buf[..n].to_vec(),
                OGG_STREAM_SERIAL,
                end_info,
                self.granule,
            )
            .context("failed to write Ogg Opus audio packet")?;
        Ok(())
    }

    pub fn finish(mut self) -> Result<(W, OggOpusFinishStats)> {
        if self.leftover_byte_len != 0 {
            bail!(
                "truncated stereo PCM16 byte stream ({} trailing unaligned byte(s))",
                self.leftover_byte_len
            );
        }
        if let Some(ref mut resampler) = self.resampler {
            self.resampled_scratch.clear();
            resampler.flush(&mut self.resampled_scratch);
            if !self.resampled_scratch.is_empty() {
                self.encoded_frames +=
                    (self.resampled_scratch.len() / OPUS_CHANNEL_COUNT) as u64;
                let drained = std::mem::take(&mut self.resampled_scratch);
                let res = self.push_encoder_pcm(&drained);
                self.resampled_scratch = drained;
                res?;
            }
        }

        if self.encoded_frames == 0 {
            bail!("cannot finish empty Ogg Opus stream");
        }

        // Feed `pre_skip` encoder-rate silence frames so the last real audio samples
        // clear the encoder lookahead, then emit all remaining tail packets with an
        // exact RFC 7845 §4.4 end-trim granule on the EOS packet.
        let pre_skip_samples = self.pre_skip_enc_frames.max(1) * OPUS_CHANNEL_COUNT;
        self.pending_pcm
            .resize(self.pending_pcm.len() + pre_skip_samples, 0);

        let total_tail_samples = self.pending_pcm.len();
        let tail_packets = total_tail_samples.div_ceil(self.frame_samples);
        let final_granule = u64::from(self.pre_skip_48k)
            .checked_add(
                self.encoded_frames
                    .checked_mul(u64::from(self.granule_ticks_per_sample))
                    .context("Ogg Opus granule overflow")?,
            )
            .context("Ogg Opus final granule overflow")?;

        let mut frame_buf = vec![0i16; self.frame_samples];
        for idx in 0..tail_packets {
            let start = idx * self.frame_samples;
            let end = (start + self.frame_samples).min(total_tail_samples);
            let copy_len = end - start;
            frame_buf[..copy_len].copy_from_slice(&self.pending_pcm[start..end]);
            frame_buf[copy_len..].fill(0);

            let n = self
                .encoder
                .encode_i16(&frame_buf, self.frame_size, &mut self.packet_buf)
                .map_err(|err| anyhow::anyhow!("Opus tail frame encode failed: {err}"))?;
            self.packets_written += 1;

            let is_last = idx + 1 == tail_packets;
            let (end_info, packet_granule) = if is_last {
                self.granule = final_granule;
                (PacketWriteEndInfo::EndStream, final_granule)
            } else {
                let step_48k =
                    (self.frame_size as u64) * u64::from(self.granule_ticks_per_sample);
                self.granule = self.granule.saturating_add(step_48k);
                let ei = if self.packets_written.is_multiple_of(OGG_PACKETS_PER_PAGE) {
                    PacketWriteEndInfo::EndPage
                } else {
                    PacketWriteEndInfo::NormalPacket
                };
                (ei, self.granule)
            };

            self.writer
                .write_packet(
                    self.packet_buf[..n].to_vec(),
                    OGG_STREAM_SERIAL,
                    end_info,
                    packet_granule,
                )
                .context("failed to write Ogg Opus tail packet")?;
        }

        let stats = OggOpusFinishStats {
            input_frames: self.input_frames,
            encoded_frames: self.encoded_frames,
            encoder_sample_rate_hz: self.encoder_sample_rate_hz,
            packets_written: self.packets_written,
            pre_skip_48k: self.pre_skip_48k,
            final_granule,
        };
        Ok((self.writer.into_inner(), stats))
    }
}

/// Validates that `path` is a structurally sound, CRC-verified stereo Ogg Opus file
/// conforming to RFC 7845 (`OpusHead`, `OpusTags`, valid channel mapping, and at least
/// one non-empty audio packet with an EOS granule yielding playable audio past `pre_skip`).
pub fn validate_ogg_opus_file(path: &Path) -> Result<()> {
    let file = File::open(path)
        .with_context(|| format!("failed to open Ogg Opus file {}", path.display()))?;
    let mut reader = PacketReader::new(BufReader::new(file));

    let head = reader
        .read_packet()
        .with_context(|| format!("corrupt Ogg stream in {}", path.display()))?
        .context("Ogg Opus file missing OpusHead packet")?;
    if !head.first_in_stream() || !head.last_in_page() || head.absgp_page() != 0 {
        bail!(
            "OpusHead in {} must occupy its own BOS page with granule 0",
            path.display()
        );
    }
    if head.data.len() < 19 || &head.data[..8] != b"OpusHead" {
        bail!(
            "first Ogg packet in {} is not a valid OpusHead",
            path.display()
        );
    }
    let version = head.data[8];
    let channels = head.data[9];
    let pre_skip = u16::from_le_bytes([head.data[10], head.data[11]]);
    let mapping_family = head.data[18];
    if version != 1 || channels != OPUS_CHANNEL_COUNT as u8 {
        bail!(
            "unsupported OpusHead in {} (version={version}, channels={channels})",
            path.display()
        );
    }
    if mapping_family == 0 {
        if head.data.len() != 19 {
            bail!(
                "OpusHead mapping_family=0 in {} must be 19 bytes (got {})",
                path.display(),
                head.data.len()
            );
        }
    } else {
        let expected_len = 21 + usize::from(channels);
        if head.data.len() != expected_len {
            bail!(
                "invalid OpusHead channel mapping table length in {} (got {}, expected {})",
                path.display(),
                head.data.len(),
                expected_len
            );
        }
        let stream_count = head.data[19];
        let coupled_count = head.data[20];
        let decoded_channels = u16::from(stream_count) + u16::from(coupled_count);
        if stream_count == 0 || coupled_count > stream_count || decoded_channels > 255 {
            bail!(
                "invalid OpusHead stream/coupled counts in {} (streams={stream_count}, coupled={coupled_count})",
                path.display()
            );
        }
        for &m in &head.data[21..expected_len] {
            if u16::from(m) >= decoded_channels && m != 255 {
                bail!(
                    "invalid OpusHead channel mapping index {m} in {} (decoded_channels={decoded_channels})",
                    path.display()
                );
            }
        }
    }

    let tags = reader
        .read_packet()
        .with_context(|| format!("corrupt Ogg stream reading OpusTags in {}", path.display()))?
        .context("Ogg Opus file missing OpusTags packet")?;
    if !tags.last_in_page() || tags.absgp_page() != 0 {
        bail!(
            "OpusTags in {} must end on its own header page with granule 0",
            path.display()
        );
    }
    if tags.data.len() < 16 || &tags.data[..8] != b"OpusTags" {
        bail!(
            "second Ogg packet in {} is not a valid OpusTags",
            path.display()
        );
    }
    let vendor_len = u32::from_le_bytes([tags.data[8], tags.data[9], tags.data[10], tags.data[11]])
        as usize;
    let Some(count_off) = 12usize.checked_add(vendor_len) else {
        bail!("OpusTags vendor length overflow in {}", path.display());
    };
    let Some(mut cursor) = count_off.checked_add(4) else {
        bail!("OpusTags header length overflow in {}", path.display());
    };
    if cursor > tags.data.len() {
        bail!("truncated OpusTags packet in {}", path.display());
    }
    let comment_count = u32::from_le_bytes([
        tags.data[count_off],
        tags.data[count_off + 1],
        tags.data[count_off + 2],
        tags.data[count_off + 3],
    ]);
    for _ in 0..comment_count {
        if cursor.saturating_add(4) > tags.data.len() {
            bail!("truncated OpusTags comment length in {}", path.display());
        }
        let comment_len = u32::from_le_bytes([
            tags.data[cursor],
            tags.data[cursor + 1],
            tags.data[cursor + 2],
            tags.data[cursor + 3],
        ]) as usize;
        cursor = cursor
            .checked_add(4)
            .and_then(|c| c.checked_add(comment_len))
            .filter(|&end| end <= tags.data.len())
            .with_context(|| format!("truncated OpusTags comment payload in {}", path.display()))?;
    }

    let mut audio_packets = 0u64;
    let mut eos_granule: Option<u64> = None;
    while let Some(pkt) = reader
        .read_packet()
        .with_context(|| format!("corrupt Ogg Opus audio page in {}", path.display()))?
    {
        if eos_granule.is_some() {
            bail!(
                "unexpected trailing Ogg packet after end-of-stream page in {}",
                path.display()
            );
        }
        if pkt.data.is_empty() {
            bail!("empty Opus audio packet in {}", path.display());
        }
        audio_packets += 1;
        if pkt.last_in_stream() {
            eos_granule = Some(pkt.absgp_page());
        }
    }
    if audio_packets == 0 {
        bail!("Ogg Opus file {} contains no audio packets", path.display());
    }
    let Some(final_granule) = eos_granule else {
        bail!(
            "Ogg Opus file {} is truncated (missing end-of-stream page)",
            path.display()
        );
    };
    if final_granule == u64::MAX || final_granule <= u64::from(pre_skip) {
        bail!(
            "Ogg Opus file {} has invalid EOS granule {} (pre_skip={pre_skip})",
            path.display(),
            final_granule
        );
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use opus1::multistream::MultistreamDecoder;
    use std::f64::consts::TAU;
    use std::fs;
    use std::io::Cursor;
    use std::path::PathBuf;
    use std::process::Command;
    use std::sync::atomic::{AtomicU64, Ordering};

    fn temp_dir(label: &str) -> PathBuf {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "heard-encoder-test-{}-{}-{id}",
            std::process::id(),
            label
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn synthesize_wideband_speech_like_left_only(sample_rate: u32, frames: usize) -> Vec<i16> {
        let mut pcm = vec![0i16; frames * 2];
        let mut rng: u64 = 0x1234_5678_9abc_def0;
        let mut lp1 = 0.0f64;
        let mut lp2 = 0.0f64;
        for i in 0..frames {
            let t = i as f64 / f64::from(sample_rate);
            let phrase = if ((t * 0.4) as usize) % 5 == 4 {
                0.05
            } else {
                1.0
            };
            let env = phrase * (0.55 + 0.45 * (TAU * 3.5 * t).sin().max(0.0));
            let f0 = 155.0 + 35.0 * (TAU * 0.7 * t).sin();
            let voiced = 0.40 * (TAU * f0 * t).sin()
                + 0.30 * (TAU * 3.0 * f0 * t).sin()
                + 0.22 * (TAU * 7.0 * f0 * t).sin()
                + 0.15 * (TAU * 13.0 * f0 * t).sin()
                + 0.10 * (TAU * 19.0 * f0 * t).sin();
            rng = rng
                .wrapping_mul(6364136223846793005)
                .wrapping_add(1442695040888963407);
            let white = ((rng >> 33) as f64 / f64::from(u32::MAX)) * 2.0 - 1.0;
            lp1 += 0.35 * (white - lp1);
            lp2 += 0.12 * (white - lp2);
            let fric = (lp1 - lp2)
                * if ((t * 7.0) as usize).is_multiple_of(3) {
                    0.45
                } else {
                    0.08
                };
            pcm[i * 2] = ((voiced + fric) * env * 14_000.0).clamp(-32767.0, 32767.0) as i16;
            pcm[i * 2 + 1] = 0;
        }
        pcm
    }

    fn decode_ogg_opus_to_stereo_i16(ogg_bytes: &[u8]) -> (Vec<i16>, u16, u64) {
        let mut reader = PacketReader::new(Cursor::new(ogg_bytes));
        let head = reader.read_packet().unwrap().unwrap();
        assert_eq!(&head.data[..8], b"OpusHead");
        assert_eq!(head.data[9], 2);
        let pre_skip = u16::from_le_bytes([head.data[10], head.data[11]]);
        assert_eq!(head.data[18], 1);
        assert_eq!(head.data[19], 2);
        assert_eq!(head.data[20], 0);
        assert_eq!(&head.data[21..23], &[0, 1]);

        let tags = reader.read_packet().unwrap().unwrap();
        assert_eq!(&tags.data[..8], b"OpusTags");

        let mut dec = MultistreamDecoder::new(SampleRate::Hz48000, 2, 2, 0, &[0, 1]).unwrap();
        let mut out_all = Vec::new();
        let mut frame_out = vec![0i16; 5760 * 2];
        let mut final_granule = 0u64;
        while let Some(pkt) = reader.read_packet().unwrap() {
            let n = dec.decode_i16(&pkt.data, 5760, &mut frame_out).unwrap();
            out_all.extend_from_slice(&frame_out[..n * 2]);
            if pkt.last_in_stream() {
                final_granule = pkt.absgp_page();
            }
        }

        // Apply RFC 7845 pre-skip and end-trim
        let total_keep_frames = final_granule.saturating_sub(u64::from(pre_skip)) as usize;
        let skip_samples = usize::from(pre_skip) * 2;
        let end_samples = (skip_samples + total_keep_frames * 2).min(out_all.len());
        (out_all[skip_samples..end_samples].to_vec(), pre_skip, final_granule)
    }

    #[test]
    fn wideband_speech_like_signal_has_zero_crosstalk_and_passes_ffmpeg_channelsplit() {
        let dir = temp_dir("crosstalk");
        let sample_rate = 48_000u32;
        let frames = (sample_rate as usize) * 3; // 3 seconds
        let pcm = synthesize_wideband_speech_like_left_only(sample_rate, frames);

        let ogg_path = dir.join("audio.ogg");
        let file = File::create(&ogg_path).unwrap();
        let mut enc = OggOpusStreamEncoder::new(
            HashingWriter::new(file),
            sample_rate,
            DEFAULT_OPUS_BITRATE_BPS,
        )
        .unwrap();
        // Stream in odd-sized slices to exercise frame boundary buffering
        for chunk in pcm.chunks(777 * 2) {
            enc.write_interleaved_i16(chunk).unwrap();
        }
        let (hashing_writer, sha256) = enc.finish().unwrap();
        let (_, streamed_sha) = hashing_writer.into_inner_and_sha256().unwrap();
        assert_eq!(sha256.input_frames, frames as u64);
        assert_eq!(sha256.encoded_frames, frames as u64);

        validate_ogg_opus_file(&ogg_path).unwrap();

        // Verify SHA-256 computed while streaming matches full file bytes on disk
        let ogg_bytes = fs::read(&ogg_path).unwrap();
        let disk_sha = hex_encode_lower(&Sha256::digest(&ogg_bytes));
        assert_eq!(streamed_sha, disk_sha);

        // Decode in pure Rust and verify exact gapless length and zero crosstalk
        let (decoded, _pre_skip, _final_granule) = decode_ogg_opus_to_stereo_i16(&ogg_bytes);
        assert_eq!(decoded.len(), frames * 2);

        let mut l_sq = 0.0f64;
        let mut r_sq = 0.0f64;
        let mut r_peak = 0i32;
        for pair in decoded.as_chunks::<2>().0 {
            l_sq += f64::from(pair[0]).powi(2);
            r_sq += f64::from(pair[1]).powi(2);
            r_peak = r_peak.max(i32::from(pair[1]).abs());
        }
        let l_rms = (l_sq / frames as f64).sqrt();
        let r_rms = (r_sq / frames as f64).sqrt();
        assert!(l_rms > 3_000.0, "expected strong speech signal on left, got rms={l_rms}");
        assert_eq!(r_peak, 0, "uncoupled dual-mono must have zero crosstalk on right");
        assert_eq!(r_rms, 0.0);

        // Also verify apps/server's exact ffmpeg channelsplit command if ffmpeg is installed
        if Command::new("ffmpeg").arg("-version").output().is_ok() {
            let left_wav = dir.join("left.wav");
            let right_wav = dir.join("right.wav");
            let status = Command::new("ffmpeg")
                .args([
                    "-hide_banner",
                    "-loglevel",
                    "error",
                    "-nostdin",
                    "-y",
                    "-i",
                    ogg_path.to_str().unwrap(),
                    "-filter_complex",
                    "channelsplit=channel_layout=stereo[left][right]",
                    "-map",
                    "[left]",
                    "-ac",
                    "1",
                    "-ar",
                    "16000",
                    "-c:a",
                    "pcm_s16le",
                    left_wav.to_str().unwrap(),
                    "-map",
                    "[right]",
                    "-ac",
                    "1",
                    "-ar",
                    "16000",
                    "-c:a",
                    "pcm_s16le",
                    right_wav.to_str().unwrap(),
                ])
                .status()
                .unwrap();
            assert!(status.success(), "ffmpeg channelsplit must succeed on audio.ogg");

            let mut lr = hound::WavReader::open(&left_wav).unwrap();
            let mut rr = hound::WavReader::open(&right_wav).unwrap();
            let l_samples: Vec<i16> = lr.samples::<i16>().map(|s| s.unwrap()).collect();
            let r_samples: Vec<i16> = rr.samples::<i16>().map(|s| s.unwrap()).collect();
            assert_eq!(l_samples.len(), 48_000);
            assert_eq!(r_samples.len(), 48_000);
            let ff_l_rms = (l_samples.iter().map(|&s| f64::from(s).powi(2)).sum::<f64>()
                / l_samples.len() as f64)
                .sqrt();
            let ff_r_rms = (r_samples.iter().map(|&s| f64::from(s).powi(2)).sum::<f64>()
                / r_samples.len() as f64)
                .sqrt();
            assert!(
                ff_l_rms > 3_000.0 && ff_l_rms < 5_000.0,
                "expected clean ffmpeg-decoded left RMS (~3950), got {ff_l_rms}"
            );
            let crosstalk_db = if ff_r_rms == 0.0 {
                f64::NEG_INFINITY
            } else {
                20.0 * (ff_r_rms / ff_l_rms).log10()
            };
            assert!(
                crosstalk_db <= -50.0,
                "expected crosstalk <= -50 dB, got {crosstalk_db:.2} dB (R_rms={ff_r_rms})"
            );
        }

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn supports_native_and_non_native_sample_rates_and_streaming_byte_boundaries() {
        for rate in [8_000u32, 16_000, 44_100, 48_000] {
            let frames = (rate as usize) / 2 + 17; // ~0.5s with non-aligned tail
            let pcm = synthesize_wideband_speech_like_left_only(rate, frames);
            let mut raw_bytes = Vec::with_capacity(pcm.len() * 2);
            for s in &pcm {
                raw_bytes.extend_from_slice(&s.to_le_bytes());
            }

            let mut enc =
                OggOpusStreamEncoder::new(Vec::new(), rate, DEFAULT_OPUS_BITRATE_BPS).unwrap();
            // Feed unaligned byte slices (13 bytes at a time) to exercise leftover_byte_tail
            for chunk in raw_bytes.chunks(13) {
                enc.write_pcm16_le_bytes(chunk).unwrap();
            }
            let (ogg_bytes, stats) = enc.finish().unwrap();
            assert_eq!(stats.input_frames, frames as u64);
            assert!(stats.packets_written >= 25);

            let dir = temp_dir(&format!("rate-{rate}"));
            let path = dir.join("audio.ogg");
            fs::write(&path, &ogg_bytes).unwrap();
            validate_ogg_opus_file(&path).unwrap();

            let (decoded, _, _) = decode_ogg_opus_to_stereo_i16(&ogg_bytes);
            let expected_48k = ((frames as u64) * 48_000) / u64::from(rate);
            let decoded_frames = (decoded.len() / 2) as u64;
            let diff = decoded_frames.abs_diff(expected_48k);
            assert!(
                diff <= 256,
                "rate {rate}: decoded_frames={decoded_frames} expected~{expected_48k}"
            );
            let _ = fs::remove_dir_all(&dir);
        }
    }

    #[test]
    fn validator_rejects_corrupt_truncated_or_non_ogg_files() {
        let dir = temp_dir("validator");
        let bad_wav = dir.join("not_ogg.ogg");
        fs::write(&bad_wav, b"RIFF0000WAVEfmt ").unwrap();
        assert!(validate_ogg_opus_file(&bad_wav).is_err());

        let empty = dir.join("empty.ogg");
        fs::write(&empty, b"").unwrap();
        assert!(validate_ogg_opus_file(&empty).is_err());

        // Valid Ogg truncated before EOS must fail
        let pcm = synthesize_wideband_speech_like_left_only(48_000, 48_000);
        let mut enc =
            OggOpusStreamEncoder::new(Vec::new(), 48_000, DEFAULT_OPUS_BITRATE_BPS).unwrap();
        enc.write_interleaved_i16(&pcm).unwrap();
        let (mut bytes, _) = enc.finish().unwrap();
        bytes.truncate(bytes.len() / 2);
        let trunc = dir.join("trunc.ogg");
        fs::write(&trunc, &bytes).unwrap();
        assert!(validate_ogg_opus_file(&trunc).is_err());

        // Truncated OpusTags (8 bytes, missing vendor_len + comment_count) must fail
        let bad_tags_path = dir.join("bad_tags.ogg");
        {
            let mut pw = PacketWriter::new(File::create(&bad_tags_path).unwrap());
            pw.write_packet(
                build_opus_head_packet(48_000, 312),
                OGG_STREAM_SERIAL,
                PacketWriteEndInfo::EndPage,
                0,
            )
            .unwrap();
            pw.write_packet(
                b"OpusTags".to_vec(),
                OGG_STREAM_SERIAL,
                PacketWriteEndInfo::EndPage,
                0,
            )
            .unwrap();
            pw.write_packet(vec![0xfc, 0x00], OGG_STREAM_SERIAL, PacketWriteEndInfo::EndStream, 1272)
                .unwrap();
        }
        assert!(validate_ogg_opus_file(&bad_tags_path).is_err());

        // Invalid OpusHead channel mapping index must fail
        let bad_map_path = dir.join("bad_map.ogg");
        {
            let mut head = build_opus_head_packet(48_000, 312);
            head[22] = 9; // out of range for streams=2, coupled=0
            let mut pw = PacketWriter::new(File::create(&bad_map_path).unwrap());
            pw.write_packet(head, OGG_STREAM_SERIAL, PacketWriteEndInfo::EndPage, 0)
                .unwrap();
            pw.write_packet(
                build_opus_tags_packet("heard-recorder"),
                OGG_STREAM_SERIAL,
                PacketWriteEndInfo::EndPage,
                0,
            )
            .unwrap();
            pw.write_packet(vec![0xfc, 0x00], OGG_STREAM_SERIAL, PacketWriteEndInfo::EndStream, 1272)
                .unwrap();
        }
        assert!(validate_ogg_opus_file(&bad_map_path).is_err());

        // EOS granule <= pre_skip (zero playable samples) must fail
        let zero_playable_path = dir.join("zero_playable.ogg");
        {
            let mut pw = PacketWriter::new(File::create(&zero_playable_path).unwrap());
            pw.write_packet(
                build_opus_head_packet(48_000, 312),
                OGG_STREAM_SERIAL,
                PacketWriteEndInfo::EndPage,
                0,
            )
            .unwrap();
            pw.write_packet(
                build_opus_tags_packet("heard-recorder"),
                OGG_STREAM_SERIAL,
                PacketWriteEndInfo::EndPage,
                0,
            )
            .unwrap();
            pw.write_packet(vec![0xfc, 0x00], OGG_STREAM_SERIAL, PacketWriteEndInfo::EndStream, 312)
                .unwrap();
        }
        assert!(validate_ogg_opus_file(&zero_playable_path).is_err());

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn finish_rejects_trailing_unaligned_pcm_bytes() {
        let mut enc =
            OggOpusStreamEncoder::new(Vec::new(), 48_000, DEFAULT_OPUS_BITRATE_BPS).unwrap();
        enc.write_pcm16_le_bytes(&[0u8; 4003]).unwrap();
        let err = enc.finish().unwrap_err();
        assert!(
            err.to_string().contains("3 trailing unaligned"),
            "unexpected error: {err:#}"
        );
    }
}
