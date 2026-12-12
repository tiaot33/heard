use crate::capture::resampler::MonoResampler;
use crate::cli::AudioCodec;
use crate::meta::hex_encode_lower;
use anyhow::{Context, Result, bail};
use opus_pure::{
    Application, MAX_PACKET_BYTES, OggOpusWriter, OpusEncoder, OpusHead, OpusTags, RateControl,
    Repacketizer,
};
use sha2::{Digest, Sha256};
use std::collections::VecDeque;
use std::fs::File;
use std::io::{self, BufReader, Read, Write};
use std::path::Path;

pub const DEFAULT_OPUS_BITRATE_BPS: u32 = 48_000;
pub const OPUS_GRANULE_RATE_HZ: u32 = 48_000;
pub const AUDIO_FILE_WAV: &str = "audio.wav";
pub const AUDIO_FILE_OGG: &str = "audio.ogg";
pub const CODEC_WAV: &str = "wav";
pub const CODEC_OGG_OPUS: &str = "ogg_opus";

const OPUS_FRAME_MS: u32 = 20;
const OPUS_CHANNEL_COUNT: usize = 2;
const OPUS_STREAM_COUNT: u8 = 2;
const OPUS_COUPLED_STREAMS: u8 = 0;
const OPUS_MAPPING_FAMILY_VORBIS: u8 = 1;
const OPUS_CHANNEL_MAPPING_STEREO: [u8; 2] = [0, 1];
const OPUS_VENDOR_STRING: &str = "heard-recorder";
const MAX_OGG_PAGE_PAYLOAD: usize = 255 * 255;
const MAX_OGG_PACKET_BYTES: usize = 16 * 1024 * 1024;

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

fn is_native_opus_sample_rate(rate_hz: u32) -> bool {
    matches!(rate_hz, 8_000 | 12_000 | 16_000 | 24_000 | 48_000)
}

/// Streaming Ogg Opus encoder for stereo PCM16 dual-track recordings.
///
/// Encodes left (`[我]`) and right (remote meeting audio) as two completely
/// independent uncoupled CELT mono Opus streams (`Application::RestrictedLowDelay`)
/// inside a standard RFC 7845 Vorbis-stereo Ogg container (`mapping_family = 1`,
/// `streams = 2`, `coupled = 0`, `mapping = [0, 1]`). Uses pure-Rust BSD-3-Clause
/// `opus-pure` with zero C/FFI dependencies and bounded O(1) streaming memory.
pub struct OggOpusStreamEncoder<W: Write> {
    writer: OggOpusWriter<W>,
    left_encoder: OpusEncoder,
    right_encoder: OpusEncoder,
    repacketizer: Repacketizer,
    resampler: Option<DualChannelResampler>,
    resampled_scratch: Vec<i16>,
    encoder_sample_rate_hz: u32,
    frame_size: usize,
    frame_samples: usize,
    granule_ticks_per_sample: u32,
    pre_skip_enc_frames: usize,
    pre_skip_48k: u16,
    pending_pcm: Vec<i16>,
    left_frame_buf: Vec<i16>,
    right_frame_buf: Vec<i16>,
    left_packet_buf: Vec<u8>,
    right_packet_buf: Vec<u8>,
    combined_packet_buf: Vec<u8>,
    leftover_byte_tail: [u8; 4],
    leftover_byte_len: usize,
    input_frames: u64,
    encoded_frames: u64,
    packets_written: u64,
}

impl<W: Write> OggOpusStreamEncoder<W> {
    pub fn new(writer: W, input_sample_rate_hz: u32, bitrate_bps: u32) -> Result<Self> {
        if input_sample_rate_hz < 8_000 {
            bail!(
                "input_sample_rate_hz must be >= 8000 for Ogg Opus encoding (got {input_sample_rate_hz})"
            );
        }
        if bitrate_bps < 1_000 {
            bail!("bitrate_bps must be >= 1000 (got {bitrate_bps})");
        }

        let (encoder_sample_rate_hz, resampler) = if is_native_opus_sample_rate(input_sample_rate_hz)
        {
            (input_sample_rate_hz, None)
        } else {
            (
                OPUS_GRANULE_RATE_HZ,
                Some(DualChannelResampler::new(
                    input_sample_rate_hz,
                    OPUS_GRANULE_RATE_HZ,
                )?),
            )
        };
        let granule_ticks_per_sample = OPUS_GRANULE_RATE_HZ / encoder_sample_rate_hz;
        let frame_size = (encoder_sample_rate_hz * OPUS_FRAME_MS / 1_000) as usize;
        let frame_samples = frame_size * OPUS_CHANNEL_COUNT;
        let per_channel_bitrate = (bitrate_bps / 2).max(500) as i32;

        // Two completely independent mono CELT encoders (RestrictedLowDelay forces CELT):
        // guarantees mathematical zero inter-channel crosstalk and avoids FFmpeg's native
        // Opus SILK decoder instability on tonal segments.
        let mut left_encoder = OpusEncoder::new(
            encoder_sample_rate_hz as i32,
            1,
            Application::RestrictedLowDelay,
        )
        .map_err(|err| anyhow::anyhow!("failed to initialize left Opus encoder: {err}"))?;
        let mut right_encoder = OpusEncoder::new(
            encoder_sample_rate_hz as i32,
            1,
            Application::RestrictedLowDelay,
        )
        .map_err(|err| anyhow::anyhow!("failed to initialize right Opus encoder: {err}"))?;
        left_encoder.bitrate_bps = per_channel_bitrate;
        right_encoder.bitrate_bps = per_channel_bitrate;
        left_encoder.rate_control = RateControl::Vbr;
        right_encoder.rate_control = RateControl::Vbr;

        let pre_skip_enc_frames = left_encoder.lookahead();
        let pre_skip_48k_u32 = (pre_skip_enc_frames as u32)
            .checked_mul(granule_ticks_per_sample)
            .context("Opus pre-skip overflow")?;
        let pre_skip_48k =
            u16::try_from(pre_skip_48k_u32).context("Opus pre-skip exceeds u16 range")?;

        let head = OpusHead {
            channel_count: OPUS_CHANNEL_COUNT as u8,
            pre_skip: pre_skip_48k,
            input_sample_rate: input_sample_rate_hz,
            output_gain_q8: 0,
            mapping_family: OPUS_MAPPING_FAMILY_VORBIS,
            stream_count: OPUS_STREAM_COUNT,
            coupled_count: OPUS_COUPLED_STREAMS,
            channel_mapping: OPUS_CHANNEL_MAPPING_STEREO.to_vec(),
        };
        let mut tags = OpusTags::new();
        tags.vendor = OPUS_VENDOR_STRING.to_owned();

        let ogg_writer = OggOpusWriter::with_tags(writer, head, tags)
            .map_err(|err| anyhow::anyhow!("failed to initialize Ogg Opus header pages: {err}"))?;

        Ok(Self {
            writer: ogg_writer,
            left_encoder,
            right_encoder,
            repacketizer: Repacketizer::new(),
            resampler,
            resampled_scratch: Vec::new(),
            encoder_sample_rate_hz,
            frame_size,
            frame_samples,
            granule_ticks_per_sample,
            pre_skip_enc_frames,
            pre_skip_48k,
            pending_pcm: Vec::with_capacity(frame_samples * 2),
            left_frame_buf: vec![0i16; frame_size],
            right_frame_buf: vec![0i16; frame_size],
            left_packet_buf: vec![0u8; MAX_PACKET_BYTES],
            right_packet_buf: vec![0u8; MAX_PACKET_BYTES],
            combined_packet_buf: Vec::with_capacity(MAX_PACKET_BYTES * 2),
            leftover_byte_tail: [0u8; 4],
            leftover_byte_len: 0,
            input_frames: 0,
            encoded_frames: 0,
            packets_written: 0,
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
                let duration_48k = (self.frame_size as u32) * self.granule_ticks_per_sample;
                let res = self.encode_and_write_frame(&frame, duration_48k);
                self.pending_pcm = frame;
                self.pending_pcm.clear();
                res?;
            }
        }

        let duration_48k = (self.frame_size as u32) * self.granule_ticks_per_sample;
        while interleaved.len().saturating_sub(offset) >= self.frame_samples {
            let frame = &interleaved[offset..offset + self.frame_samples];
            self.encode_and_write_frame(frame, duration_48k)?;
            offset += self.frame_samples;
        }

        if offset < interleaved.len() {
            self.pending_pcm.extend_from_slice(&interleaved[offset..]);
        }
        Ok(())
    }

    fn encode_and_write_frame(&mut self, frame: &[i16], duration_48k: u32) -> Result<()> {
        for (idx, pair) in frame.as_chunks::<2>().0.iter().enumerate() {
            self.left_frame_buf[idx] = pair[0];
            self.right_frame_buf[idx] = pair[1];
        }

        let nl = self
            .left_encoder
            .encode_s16(&self.left_frame_buf, self.frame_size, &mut self.left_packet_buf)
            .map_err(|err| anyhow::anyhow!("left Opus frame encode failed: {err}"))?;
        let nr = self
            .right_encoder
            .encode_s16(
                &self.right_frame_buf,
                self.frame_size,
                &mut self.right_packet_buf,
            )
            .map_err(|err| anyhow::anyhow!("right Opus frame encode failed: {err}"))?;

        self.repacketizer.clear();
        self.repacketizer
            .cat(&self.left_packet_buf[..nl])
            .map_err(|err| anyhow::anyhow!("left Opus repacketize failed: {err}"))?;
        self.combined_packet_buf.clear();
        self.repacketizer
            .out_self_delimited_into(&mut self.combined_packet_buf)
            .map_err(|err| anyhow::anyhow!("left Opus self-delimited framing failed: {err}"))?;
        self.combined_packet_buf
            .extend_from_slice(&self.right_packet_buf[..nr]);

        self.writer
            .write_packet_with_duration(&self.combined_packet_buf, duration_48k)
            .map_err(|err| anyhow::anyhow!("failed to write Ogg Opus packet: {err}"))?;
        self.packets_written += 1;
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
        let full_frame_48k = (self.frame_size as u32) * self.granule_ticks_per_sample;

        let mut frame_buf = vec![0i16; self.frame_samples];
        for idx in 0..tail_packets {
            let start = idx * self.frame_samples;
            let end = (start + self.frame_samples).min(total_tail_samples);
            let copy_len = end - start;
            frame_buf[..copy_len].copy_from_slice(&self.pending_pcm[start..end]);
            frame_buf[copy_len..].fill(0);

            let is_last = idx + 1 == tail_packets;
            let duration_48k = if is_last {
                let current_g = u64::try_from(self.writer.granule())
                    .context("Ogg Opus granule became negative")?;
                let delta = final_granule
                    .checked_sub(current_g)
                    .context("Ogg Opus final granule precedes current granule")?;
                u32::try_from(delta).context("Ogg Opus final packet duration overflow")?
            } else {
                full_frame_48k
            };

            self.encode_and_write_frame(&frame_buf, duration_48k)?;
        }

        let inner = self
            .writer
            .finish()
            .map_err(|err| anyhow::anyhow!("failed to finalize Ogg Opus EOS page: {err}"))?;
        let stats = OggOpusFinishStats {
            input_frames: self.input_frames,
            encoded_frames: self.encoded_frames,
            encoder_sample_rate_hz: self.encoder_sample_rate_hz,
            packets_written: self.packets_written,
            pre_skip_48k: self.pre_skip_48k,
            final_granule,
        };
        Ok((inner, stats))
    }
}

fn ogg_crc32(header_zeroed: &[u8], lacing: &[u8], body: &[u8]) -> u32 {
    let mut crc = 0u32;
    for slice in [header_zeroed, lacing, body] {
        for &b in slice {
            crc ^= u32::from(b) << 24;
            for _ in 0..8 {
                if crc & 0x8000_0000 != 0 {
                    crc = (crc << 1) ^ 0x04c1_1db7;
                } else {
                    crc <<= 1;
                }
            }
        }
    }
    crc
}

struct RawOggPage {
    header_type: u8,
    granule: u64,
    serial: u32,
    sequence: u32,
    lacing: Vec<u8>,
    body: Vec<u8>,
}

fn read_next_ogg_page<R: Read>(reader: &mut R) -> Result<Option<RawOggPage>> {
    let mut hdr = [0u8; 27];
    let mut read_so_far = 0usize;
    while read_so_far < hdr.len() {
        let n = reader.read(&mut hdr[read_so_far..])?;
        if n == 0 {
            if read_so_far == 0 {
                return Ok(None);
            }
            bail!("truncated Ogg page header ({read_so_far} bytes before EOF)");
        }
        read_so_far += n;
    }

    if &hdr[0..4] != b"OggS" {
        bail!("invalid Ogg page capture pattern {:?}", &hdr[0..4]);
    }
    if hdr[4] != 0 {
        bail!("unsupported Ogg page structure version {}", hdr[4]);
    }
    let header_type = hdr[5];
    let granule = u64::from_le_bytes(hdr[6..14].try_into().expect("8 bytes"));
    let serial = u32::from_le_bytes(hdr[14..18].try_into().expect("4 bytes"));
    let sequence = u32::from_le_bytes(hdr[18..22].try_into().expect("4 bytes"));
    let expected_crc = u32::from_le_bytes(hdr[22..26].try_into().expect("4 bytes"));
    let segment_count = usize::from(hdr[26]);

    let mut lacing = vec![0u8; segment_count];
    reader
        .read_exact(&mut lacing)
        .context("truncated Ogg page segment table")?;

    let body_len: usize = lacing.iter().map(|&s| usize::from(s)).sum();
    if body_len > MAX_OGG_PAGE_PAYLOAD {
        bail!("Ogg page payload exceeds maximum size ({body_len} bytes)");
    }
    let mut body = vec![0u8; body_len];
    reader
        .read_exact(&mut body)
        .context("truncated Ogg page payload")?;

    let mut hdr_zero_crc = hdr;
    hdr_zero_crc[22..26].fill(0);
    let actual_crc = ogg_crc32(&hdr_zero_crc, &lacing, &body);
    if actual_crc != expected_crc {
        bail!(
            "Ogg page {sequence} CRC-32 mismatch (expected {expected_crc:#010x}, got {actual_crc:#010x})"
        );
    }

    Ok(Some(RawOggPage {
        header_type,
        granule,
        serial,
        sequence,
        lacing,
        body,
    }))
}

fn opus_toc_frame_samples_48k(toc: u8) -> u64 {
    let config = toc >> 3;
    if config < 12 {
        match config & 0x03 {
            0 => 480,
            1 => 960,
            2 => 1_920,
            _ => 2_880,
        }
    } else if config < 16 {
        if (config & 0x01) == 0 { 480 } else { 960 }
    } else {
        match config & 0x03 {
            0 => 120,
            1 => 240,
            2 => 480,
            _ => 960,
        }
    }
}

fn read_opus_frame_length(data: &[u8], pos: &mut usize) -> Result<usize> {
    let b0 = *data
        .get(*pos)
        .context("truncated Opus frame length byte 0")?;
    *pos += 1;
    if b0 < 252 {
        return Ok(usize::from(b0));
    }
    let b1 = *data
        .get(*pos)
        .context("truncated Opus frame length byte 1")?;
    *pos += 1;
    Ok(usize::from(b0) + 4 * usize::from(b1))
}

/// Validates one RFC 6716 Opus stream packet (optionally self-delimited per Appendix B)
/// and returns `(bytes_consumed, total_samples_48k)`.
fn parse_opus_stream_packet(data: &[u8], self_delimited: bool) -> Result<(usize, u64)> {
    if data.is_empty() {
        bail!("empty Opus stream packet");
    }
    let toc = data[0];
    let frame_samples = opus_toc_frame_samples_48k(toc);
    let code = toc & 0x03;
    let mut pos = 1usize;

    let (consumed, frame_count) = match code {
        0 => {
            if self_delimited {
                let len = read_opus_frame_length(data, &mut pos)?;
                let end = pos
                    .checked_add(len)
                    .filter(|&e| e <= data.len())
                    .context("self-delimited code-0 Opus frame exceeds packet bounds")?;
                (end, 1u64)
            } else {
                (data.len(), 1u64)
            }
        }
        1 => {
            if self_delimited {
                let len = read_opus_frame_length(data, &mut pos)?;
                let end = pos
                    .checked_add(len.saturating_mul(2))
                    .filter(|&e| e <= data.len())
                    .context("self-delimited code-1 Opus frames exceed packet bounds")?;
                (end, 2u64)
            } else {
                let rem = data.len() - pos;
                if !rem.is_multiple_of(2) {
                    bail!("code-1 Opus packet payload length {rem} is not even");
                }
                (data.len(), 2u64)
            }
        }
        2 => {
            let len1 = read_opus_frame_length(data, &mut pos)?;
            if self_delimited {
                let len2 = read_opus_frame_length(data, &mut pos)?;
                let end = pos
                    .checked_add(len1)
                    .and_then(|v| v.checked_add(len2))
                    .filter(|&e| e <= data.len())
                    .context("self-delimited code-2 Opus frames exceed packet bounds")?;
                (end, 2u64)
            } else {
                let min_end = pos
                    .checked_add(len1)
                    .filter(|&e| e <= data.len())
                    .context("code-2 Opus first frame exceeds packet bounds")?;
                let _ = min_end;
                (data.len(), 2u64)
            }
        }
        3 => {
            let count_byte = *data
                .get(pos)
                .context("truncated code-3 Opus frame count byte")?;
            pos += 1;
            let vbr = (count_byte & 0x80) != 0;
            let has_pad = (count_byte & 0x40) != 0;
            let m = usize::from(count_byte & 0x3f);
            if m == 0 || m > 48 {
                bail!("invalid code-3 Opus frame count {m}");
            }
            let mut pad_bytes = 0usize;
            if has_pad {
                loop {
                    let p = *data
                        .get(pos)
                        .context("truncated code-3 Opus padding length")?;
                    pos += 1;
                    if p == 255 {
                        pad_bytes = pad_bytes
                            .checked_add(254)
                            .context("Opus padding overflow")?;
                    } else {
                        pad_bytes = pad_bytes
                            .checked_add(usize::from(p))
                            .context("Opus padding overflow")?;
                        break;
                    }
                }
            }
            if vbr {
                let len_count = if self_delimited { m } else { m - 1 };
                let mut coded_sum = 0usize;
                for _ in 0..len_count {
                    let fl = read_opus_frame_length(data, &mut pos)?;
                    coded_sum = coded_sum
                        .checked_add(fl)
                        .context("Opus VBR frame sum overflow")?;
                }
                let needed = pos
                    .checked_add(coded_sum)
                    .and_then(|v| v.checked_add(pad_bytes))
                    .filter(|&e| e <= data.len())
                    .context("code-3 VBR Opus frames + padding exceed packet bounds")?;
                let end = if self_delimited { needed } else { data.len() };
                (end, m as u64)
            } else if self_delimited {
                let fl = read_opus_frame_length(data, &mut pos)?;
                let end = pos
                    .checked_add(fl.saturating_mul(m))
                    .and_then(|v| v.checked_add(pad_bytes))
                    .filter(|&e| e <= data.len())
                    .context("self-delimited code-3 CBR Opus frames exceed packet bounds")?;
                (end, m as u64)
            } else {
                let payload_rem = data
                    .len()
                    .checked_sub(pos)
                    .and_then(|v| v.checked_sub(pad_bytes))
                    .context("code-3 CBR Opus padding exceeds packet bounds")?;
                if !payload_rem.is_multiple_of(m) {
                    bail!("code-3 CBR Opus payload ({payload_rem}) not divisible by {m}");
                }
                (data.len(), m as u64)
            }
        }
        _ => unreachable!(),
    };

    let total_samples = frame_samples
        .checked_mul(frame_count)
        .context("Opus packet sample count overflow")?;
    if total_samples == 0 || total_samples > 5_760 {
        bail!("Opus packet duration {total_samples} exceeds RFC 6716 120 ms limit");
    }
    Ok((consumed, total_samples))
}

fn validate_multistream_opus_packet(packet: &[u8], stream_count: u8) -> Result<u64> {
    let streams = usize::from(stream_count);
    let mut offset = 0usize;
    let mut expected_samples: Option<u64> = None;

    for s in 0..streams {
        let is_last = s + 1 == streams;
        let slice = packet
            .get(offset..)
            .filter(|sl| !sl.is_empty())
            .with_context(|| {
                format!("Opus multistream packet missing stream {s} of {streams}")
            })?;
        let (consumed, samples_48k) = parse_opus_stream_packet(slice, !is_last)?;
        if let Some(prev) = expected_samples {
            if prev != samples_48k {
                bail!(
                    "Opus multistream packet stream {s} duration ({samples_48k}) disagrees with stream 0 ({prev})"
                );
            }
        } else {
            expected_samples = Some(samples_48k);
        }
        offset += consumed;
    }

    if offset != packet.len() {
        bail!(
            "Opus multistream packet has {} unconsumed trailing byte(s)",
            packet.len() - offset
        );
    }
    expected_samples.context("Opus multistream packet contained no streams")
}

fn validate_opus_head_packet(data: &[u8], path: &Path) -> Result<(u16, u8)> {
    if data.len() < 19 || &data[..8] != b"OpusHead" {
        bail!("first Ogg packet in {} is not a valid OpusHead", path.display());
    }
    let version = data[8];
    let channels = data[9];
    let pre_skip = u16::from_le_bytes([data[10], data[11]]);
    let mapping_family = data[18];
    if version != 1 || channels != OPUS_CHANNEL_COUNT as u8 {
        bail!(
            "unsupported OpusHead in {} (version={version}, channels={channels})",
            path.display()
        );
    }
    let stream_count = if mapping_family == 0 {
        if data.len() != 19 {
            bail!(
                "OpusHead mapping_family=0 in {} must be 19 bytes (got {})",
                path.display(),
                data.len()
            );
        }
        1u8
    } else {
        let expected_len = 21 + usize::from(channels);
        if data.len() != expected_len {
            bail!(
                "invalid OpusHead channel mapping table length in {} (got {}, expected {})",
                path.display(),
                data.len(),
                expected_len
            );
        }
        let stream_count = data[19];
        let coupled_count = data[20];
        let decoded_channels = u16::from(stream_count) + u16::from(coupled_count);
        if stream_count == 0 || coupled_count > stream_count || decoded_channels > 255 {
            bail!(
                "invalid OpusHead stream/coupled counts in {} (streams={stream_count}, coupled={coupled_count})",
                path.display()
            );
        }
        for &m in &data[21..expected_len] {
            if u16::from(m) >= decoded_channels && m != 255 {
                bail!(
                    "invalid OpusHead channel mapping index {m} in {} (decoded_channels={decoded_channels})",
                    path.display()
                );
            }
        }
        stream_count
    };
    Ok((pre_skip, stream_count))
}

fn validate_opus_tags_packet(data: &[u8], path: &Path) -> Result<()> {
    if data.len() < 16 || &data[..8] != b"OpusTags" {
        bail!("second Ogg packet in {} is not a valid OpusTags", path.display());
    }
    let vendor_len = u32::from_le_bytes([data[8], data[9], data[10], data[11]]) as usize;
    let count_off = 12usize
        .checked_add(vendor_len)
        .context("OpusTags vendor length overflow")?;
    let mut cursor = count_off
        .checked_add(4)
        .filter(|&end| end <= data.len())
        .with_context(|| format!("truncated OpusTags packet in {}", path.display()))?;
    let comment_count = u32::from_le_bytes([
        data[count_off],
        data[count_off + 1],
        data[count_off + 2],
        data[count_off + 3],
    ]);
    for _ in 0..comment_count {
        if cursor.saturating_add(4) > data.len() {
            bail!("truncated OpusTags comment length in {}", path.display());
        }
        let comment_len = u32::from_le_bytes([
            data[cursor],
            data[cursor + 1],
            data[cursor + 2],
            data[cursor + 3],
        ]) as usize;
        cursor = cursor
            .checked_add(4)
            .and_then(|c| c.checked_add(comment_len))
            .filter(|&end| end <= data.len())
            .with_context(|| format!("truncated OpusTags comment payload in {}", path.display()))?;
    }
    Ok(())
}

fn extract_single_page_packet(page: &RawOggPage, label: &str, path: &Path) -> Result<Vec<u8>> {
    if page.lacing.is_empty() {
        bail!("{label} page in {} has no lacing segments", path.display());
    }
    let mut completed = 0usize;
    for &seg in &page.lacing {
        if seg < 255 {
            completed += 1;
        }
    }
    if completed != 1 || *page.lacing.last().unwrap_or(&255) == 255 {
        bail!(
            "{label} page in {} must contain exactly one complete packet",
            path.display()
        );
    }
    Ok(page.body.clone())
}

/// Validates that `path` is a structurally sound, CRC-verified single-stream stereo Ogg Opus
/// file conforming to RFC 3533 / RFC 6716 / RFC 7845:
/// - Single logical serial number and contiguous page sequence numbers (`0, 1, 2, ...`)
/// - Valid `OpusHead` on Page 0 (BOS, granule 0) and `OpusTags` on Page 1 (granule 0)
/// - Every audio packet parses cleanly as a valid `stream_count`-stream RFC 6716 packet
/// - Strict monotonic granule progression matching packet durations on non-EOS pages,
///   valid RFC 7845 §4.4 end-trim on EOS yielding `> pre_skip` playable samples
/// - Exact physical EOF immediately following the EOS page (zero trailing garbage bytes)
pub fn validate_ogg_opus_file(path: &Path) -> Result<()> {
    let file = File::open(path)
        .with_context(|| format!("failed to open Ogg Opus file {}", path.display()))?;
    let mut reader = BufReader::new(file);

    // Page 0: OpusHead (BOS, granule 0, sequence 0)
    let page0 = read_next_ogg_page(&mut reader)?
        .with_context(|| format!("Ogg Opus file {} is empty", path.display()))?;
    if page0.header_type != 0x02 || page0.granule != 0 || page0.sequence != 0 {
        bail!(
            "OpusHead page in {} must have BOS=1, cont=0, EOS=0, granule=0, seq=0 (got type={:#04x}, granule={}, seq={})",
            path.display(),
            page0.header_type,
            page0.granule,
            page0.sequence
        );
    }
    let stream_serial = page0.serial;
    let head_pkt = extract_single_page_packet(&page0, "OpusHead", path)?;
    let (pre_skip, stream_count) = validate_opus_head_packet(&head_pkt, path)?;

    // Page 1: OpusTags (may span continuation pages if very large, ends with granule 0)
    let mut expected_seq = 1u32;
    let mut tags_pkt = Vec::new();
    loop {
        let page = read_next_ogg_page(&mut reader)?
            .with_context(|| format!("Ogg Opus file {} missing OpusTags page", path.display()))?;
        if page.serial != stream_serial || page.sequence != expected_seq {
            bail!(
                "OpusTags page in {} has mismatched serial/sequence (serial={:#x}/{:#x}, seq={}/{})",
                path.display(),
                page.serial,
                stream_serial,
                page.sequence,
                expected_seq
            );
        }
        expected_seq = expected_seq
            .checked_add(1)
            .context("Ogg page sequence overflow")?;

        let is_continued = (page.header_type & 0x01) != 0;
        let is_bos = (page.header_type & 0x02) != 0;
        let is_eos = (page.header_type & 0x04) != 0;
        if is_bos || is_eos || is_continued != !tags_pkt.is_empty() {
            bail!(
                "invalid OpusTags page flags {:#04x} in {}",
                page.header_type,
                path.display()
            );
        }

        let mut body_pos = 0usize;
        let mut completed_on_page = 0usize;
        for &seg in &page.lacing {
            let seg_len = usize::from(seg);
            tags_pkt.extend_from_slice(&page.body[body_pos..body_pos + seg_len]);
            body_pos += seg_len;
            if tags_pkt.len() > MAX_OGG_PACKET_BYTES {
                bail!("OpusTags packet exceeds safety limit in {}", path.display());
            }
            if seg < 255 {
                completed_on_page += 1;
            }
        }
        if completed_on_page > 1 {
            bail!(
                "OpusTags page in {} contains extra packets on header page",
                path.display()
            );
        }
        if completed_on_page == 1 {
            if page.granule != 0 || *page.lacing.last().unwrap_or(&255) == 255 {
                bail!(
                    "OpusTags page in {} must end cleanly with granule 0",
                    path.display()
                );
            }
            break;
        }
        if page.granule != u64::MAX {
            bail!(
                "continued OpusTags page in {} must carry granule -1",
                path.display()
            );
        }
    }
    validate_opus_tags_packet(&tags_pkt, path)?;

    // Audio pages: Page 2 .. EOS
    let mut audio_packets = 0u64;
    let mut cumulative_granule = 0u64;
    let mut pending_packet = Vec::new();
    let mut saw_eos = false;

    while let Some(page) = read_next_ogg_page(&mut reader)? {
        if saw_eos {
            bail!(
                "unexpected trailing Ogg page after end-of-stream in {}",
                path.display()
            );
        }
        if page.serial != stream_serial {
            bail!(
                "audio page {} in {} switched logical stream serial ({:#x} != {:#x})",
                page.sequence,
                path.display(),
                page.serial,
                stream_serial
            );
        }
        if page.sequence != expected_seq {
            bail!(
                "audio page sequence gap in {} (got {}, expected {})",
                path.display(),
                page.sequence,
                expected_seq
            );
        }
        expected_seq = expected_seq
            .checked_add(1)
            .context("Ogg page sequence overflow")?;

        let is_continued = (page.header_type & 0x01) != 0;
        let is_bos = (page.header_type & 0x02) != 0;
        let is_eos = (page.header_type & 0x04) != 0;
        if is_bos {
            bail!("unexpected BOS flag on audio page {} in {}", page.sequence, path.display());
        }
        if is_continued != !pending_packet.is_empty() {
            bail!(
                "invalid continuation flag on audio page {} in {}",
                page.sequence,
                path.display()
            );
        }

        let mut body_pos = 0usize;
        let mut page_completed_packets = 0u64;
        let mut page_samples_48k = 0u64;

        for &seg in &page.lacing {
            let seg_len = usize::from(seg);
            pending_packet.extend_from_slice(&page.body[body_pos..body_pos + seg_len]);
            body_pos += seg_len;
            if pending_packet.len() > MAX_OGG_PACKET_BYTES {
                bail!("Opus audio packet exceeds safety limit in {}", path.display());
            }
            if seg < 255 {
                let pkt_samples = validate_multistream_opus_packet(&pending_packet, stream_count)
                    .with_context(|| {
                    format!(
                        "invalid Opus audio packet on page {} in {}",
                        page.sequence,
                        path.display()
                    )
                })?;
                page_samples_48k = page_samples_48k
                    .checked_add(pkt_samples)
                    .context("Ogg page sample count overflow")?;
                page_completed_packets += 1;
                audio_packets += 1;
                pending_packet.clear();
            }
        }

        if page_completed_packets == 0 {
            if is_eos {
                bail!(
                    "EOS page {} in {} completed no Opus packet",
                    page.sequence,
                    path.display()
                );
            }
            if page.granule != u64::MAX {
                bail!(
                    "continuation audio page {} in {} must carry granule -1 (got {})",
                    page.sequence,
                    path.display(),
                    page.granule
                );
            }
            continue;
        }

        if page.granule == u64::MAX {
            bail!(
                "audio page {} in {} completed packets without a valid granule position",
                page.sequence,
                path.display()
            );
        }

        let expected_full_granule = cumulative_granule
            .checked_add(page_samples_48k)
            .context("Ogg granule overflow")?;
        if is_eos {
            if !pending_packet.is_empty() {
                bail!(
                    "EOS page {} in {} left an unterminated Opus packet",
                    page.sequence,
                    path.display()
                );
            }
            if page.granule <= cumulative_granule || page.granule > expected_full_granule {
                bail!(
                    "EOS page {} in {} has out-of-range end-trim granule {} (expected {} < g <= {})",
                    page.sequence,
                    path.display(),
                    page.granule,
                    cumulative_granule,
                    expected_full_granule
                );
            }
            if page.granule <= u64::from(pre_skip) {
                bail!(
                    "Ogg Opus file {} EOS granule {} yields zero playable samples (pre_skip={pre_skip})",
                    path.display(),
                    page.granule
                );
            }
            saw_eos = true;
            cumulative_granule = page.granule;
        } else {
            if page.granule != expected_full_granule {
                bail!(
                    "non-EOS audio page {} in {} granule {} disagrees with decoded packet samples (expected {})",
                    page.sequence,
                    path.display(),
                    page.granule,
                    expected_full_granule
                );
            }
            cumulative_granule = page.granule;
        }
    }

    if audio_packets == 0 {
        bail!("Ogg Opus file {} contains no audio packets", path.display());
    }
    if !saw_eos {
        bail!(
            "Ogg Opus file {} is truncated (missing end-of-stream page)",
            path.display()
        );
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use opus_pure::{OggOpusReader, OpusDecoder, Trim};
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

    fn decode_ogg_opus_to_stereo_i16(ogg_bytes: &[u8]) -> (Vec<i16>, u16, i64) {
        let mut reader = OggOpusReader::new(Cursor::new(ogg_bytes)).unwrap();
        let head = reader.head().clone();
        assert_eq!(head.channel_count, 2);
        assert_eq!(head.mapping_family, 1);
        assert_eq!(head.stream_count, 2);
        assert_eq!(head.coupled_count, 0);
        assert_eq!(head.channel_mapping, vec![0, 1]);

        let mut dec_l = OpusDecoder::new(48_000, 1).unwrap();
        let mut dec_r = OpusDecoder::new(48_000, 1).unwrap();
        let mut trim = Trim::new(&head, 48_000, 2).unwrap();

        let mut out_l = vec![0i16; 5760];
        let mut out_r = vec![0i16; 5760];
        let mut interleaved = Vec::with_capacity(5760 * 2);
        let mut pcm = Vec::new();
        let mut last_granule = 0i64;

        while let Some(pkt) = reader.read_packet().unwrap() {
            let (l_consumed, _) = parse_opus_stream_packet(&pkt.data, true).unwrap();
            let l_raw = &pkt.data[..l_consumed];
            // Strip the Appendix B self-delimited length prefix on stream 0 for single-stream decode
            let mut rp = Repacketizer::new();
            let l_regular = strip_self_delimited_code0(l_raw);
            let _ = &mut rp;
            let nl = dec_l.decode_s16(&l_regular, 5760, &mut out_l).unwrap();
            let nr = dec_r
                .decode_s16(&pkt.data[l_consumed..], 5760, &mut out_r)
                .unwrap();
            assert_eq!(nl, nr);
            interleaved.clear();
            for i in 0..nl {
                interleaved.push(out_l[i]);
                interleaved.push(out_r[i]);
            }
            pcm.extend_from_slice(trim.keep(&pkt, &interleaved));
            last_granule = pkt.page_granule;
        }
        (pcm, head.pre_skip, last_granule)
    }

    fn strip_self_delimited_code0(pkt: &[u8]) -> Vec<u8> {
        let mut pos = 1usize;
        let len = read_opus_frame_length(pkt, &mut pos).unwrap();
        let mut out = Vec::with_capacity(1 + len);
        out.push(pkt[0]);
        out.extend_from_slice(&pkt[pos..pos + len]);
        out
    }

    fn make_raw_ogg_page(
        header_type: u8,
        granule: u64,
        serial: u32,
        sequence: u32,
        packets: &[&[u8]],
    ) -> Vec<u8> {
        let mut lacing = Vec::new();
        let mut body = Vec::new();
        for pkt in packets {
            let mut rem = pkt.len();
            while rem >= 255 {
                lacing.push(255);
                rem -= 255;
            }
            lacing.push(rem as u8);
            body.extend_from_slice(pkt);
        }
        let mut hdr = [0u8; 27];
        hdr[0..4].copy_from_slice(b"OggS");
        hdr[4] = 0;
        hdr[5] = header_type;
        hdr[6..14].copy_from_slice(&granule.to_le_bytes());
        hdr[14..18].copy_from_slice(&serial.to_le_bytes());
        hdr[18..22].copy_from_slice(&sequence.to_le_bytes());
        hdr[26] = lacing.len() as u8;
        let crc = ogg_crc32(&hdr, &lacing, &body);
        hdr[22..26].copy_from_slice(&crc.to_le_bytes());

        let mut page = Vec::with_capacity(27 + lacing.len() + body.len());
        page.extend_from_slice(&hdr);
        page.extend_from_slice(&lacing);
        page.extend_from_slice(&body);
        page
    }

    fn valid_opus_head_bytes() -> Vec<u8> {
        let mut buf = Vec::with_capacity(23);
        buf.extend_from_slice(b"OpusHead");
        buf.push(1);
        buf.push(2);
        buf.extend_from_slice(&120u16.to_le_bytes());
        buf.extend_from_slice(&48_000u32.to_le_bytes());
        buf.extend_from_slice(&0i16.to_le_bytes());
        buf.push(1); // mapping_family = 1
        buf.push(2); // stream_count = 2
        buf.push(0); // coupled_count = 0
        buf.extend_from_slice(&[0, 1]);
        buf
    }

    fn valid_opus_tags_bytes() -> Vec<u8> {
        let vendor = b"heard-recorder";
        let mut buf = Vec::with_capacity(16 + vendor.len());
        buf.extend_from_slice(b"OpusTags");
        buf.extend_from_slice(&(vendor.len() as u32).to_le_bytes());
        buf.extend_from_slice(vendor);
        buf.extend_from_slice(&0u32.to_le_bytes());
        buf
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
        for chunk in pcm.chunks(777 * 2) {
            enc.write_interleaved_i16(chunk).unwrap();
        }
        let (hashing_writer, stats) = enc.finish().unwrap();
        let (_, streamed_sha) = hashing_writer.into_inner_and_sha256().unwrap();
        assert_eq!(stats.input_frames, frames as u64);
        assert_eq!(stats.encoded_frames, frames as u64);

        validate_ogg_opus_file(&ogg_path).unwrap();

        let ogg_bytes = fs::read(&ogg_path).unwrap();
        let disk_sha = hex_encode_lower(&Sha256::digest(&ogg_bytes));
        assert_eq!(streamed_sha, disk_sha);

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
            let frames = (rate as usize) / 2 + 17;
            let pcm = synthesize_wideband_speech_like_left_only(rate, frames);
            let mut raw_bytes = Vec::with_capacity(pcm.len() * 2);
            for s in &pcm {
                raw_bytes.extend_from_slice(&s.to_le_bytes());
            }

            let mut enc =
                OggOpusStreamEncoder::new(Vec::new(), rate, DEFAULT_OPUS_BITRATE_BPS).unwrap();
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
    fn validator_rejects_corrupt_truncated_cross_stream_and_malformed_rfc7845_files() {
        let dir = temp_dir("validator");
        let serial = 0x1122_3344u32;
        let head = valid_opus_head_bytes();
        let tags = valid_opus_tags_bytes();
        // Valid 20 ms 2-stream CELT packet: stream 0 (code 0, 20ms CELT, self-delimited 1 byte) + stream 1 (code 0, 20ms CELT, 1 byte)
        let valid_2stream_pkt: &[u8] = &[0xf8, 0x01, 0x00, 0xf8, 0x00];

        // 1. Non-Ogg & empty
        let bad_wav = dir.join("not_ogg.ogg");
        fs::write(&bad_wav, b"RIFF0000WAVEfmt ").unwrap();
        assert!(validate_ogg_opus_file(&bad_wav).is_err());

        let empty = dir.join("empty.ogg");
        fs::write(&empty, b"").unwrap();
        assert!(validate_ogg_opus_file(&empty).is_err());

        // 2. Truncated valid Ogg
        let pcm = synthesize_wideband_speech_like_left_only(48_000, 48_000);
        let mut enc =
            OggOpusStreamEncoder::new(Vec::new(), 48_000, DEFAULT_OPUS_BITRATE_BPS).unwrap();
        enc.write_interleaved_i16(&pcm).unwrap();
        let (valid_bytes, _) = enc.finish().unwrap();

        let mut trunc_bytes = valid_bytes.clone();
        trunc_bytes.truncate(trunc_bytes.len() / 2);
        let trunc = dir.join("trunc.ogg");
        fs::write(&trunc, &trunc_bytes).unwrap();
        assert!(validate_ogg_opus_file(&trunc).is_err());

        // 3. Trailing garbage bytes after EOS must fail
        let mut with_junk = valid_bytes;
        with_junk.extend_from_slice(b"JUNK_TRAILING_BYTES");
        let junk_path = dir.join("trailing_junk.ogg");
        fs::write(&junk_path, &with_junk).unwrap();
        assert!(validate_ogg_opus_file(&junk_path).is_err());

        // 4. Truncated OpusTags (8 bytes) must fail
        let mut bad_tags = make_raw_ogg_page(0x02, 0, serial, 0, &[&head]);
        bad_tags.extend_from_slice(&make_raw_ogg_page(0x00, 0, serial, 1, &[b"OpusTags"]));
        bad_tags.extend_from_slice(&make_raw_ogg_page(0x04, 960, serial, 2, &[valid_2stream_pkt]));
        let bad_tags_path = dir.join("bad_tags.ogg");
        fs::write(&bad_tags_path, &bad_tags).unwrap();
        assert!(validate_ogg_opus_file(&bad_tags_path).is_err());

        // 5. Invalid OpusHead channel mapping index must fail
        let mut bad_head = head.clone();
        bad_head[22] = 9;
        let mut bad_map = make_raw_ogg_page(0x02, 0, serial, 0, &[&bad_head]);
        bad_map.extend_from_slice(&make_raw_ogg_page(0x00, 0, serial, 1, &[&tags]));
        bad_map.extend_from_slice(&make_raw_ogg_page(0x04, 960, serial, 2, &[valid_2stream_pkt]));
        let bad_map_path = dir.join("bad_map.ogg");
        fs::write(&bad_map_path, &bad_map).unwrap();
        assert!(validate_ogg_opus_file(&bad_map_path).is_err());

        // 6. Cross-logical-stream serial mismatch must fail
        let mut cross_serial = make_raw_ogg_page(0x02, 0, serial, 0, &[&head]);
        cross_serial.extend_from_slice(&make_raw_ogg_page(0x00, 0, serial, 1, &[&tags]));
        cross_serial.extend_from_slice(&make_raw_ogg_page(
            0x04,
            960,
            serial ^ 0xFF,
            2,
            &[valid_2stream_pkt],
        ));
        let cross_path = dir.join("cross_serial.ogg");
        fs::write(&cross_path, &cross_serial).unwrap();
        assert!(validate_ogg_opus_file(&cross_path).is_err());

        // 7. 1-byte packet on a 2-stream header must fail
        let mut one_byte = make_raw_ogg_page(0x02, 0, serial, 0, &[&head]);
        one_byte.extend_from_slice(&make_raw_ogg_page(0x00, 0, serial, 1, &[&tags]));
        one_byte.extend_from_slice(&make_raw_ogg_page(0x04, 960, serial, 2, &[&[0xf8]]));
        let one_byte_path = dir.join("one_byte_2stream.ogg");
        fs::write(&one_byte_path, &one_byte).unwrap();
        assert!(validate_ogg_opus_file(&one_byte_path).is_err());

        // 8. Non-EOS page with bogus granule=1 (mismatching 960 decoded samples) must fail
        let mut bad_granule = make_raw_ogg_page(0x02, 0, serial, 0, &[&head]);
        bad_granule.extend_from_slice(&make_raw_ogg_page(0x00, 0, serial, 1, &[&tags]));
        bad_granule.extend_from_slice(&make_raw_ogg_page(0x00, 1, serial, 2, &[valid_2stream_pkt]));
        bad_granule.extend_from_slice(&make_raw_ogg_page(
            0x04,
            961,
            serial,
            3,
            &[valid_2stream_pkt],
        ));
        let bad_granule_path = dir.join("bad_granule.ogg");
        fs::write(&bad_granule_path, &bad_granule).unwrap();
        assert!(validate_ogg_opus_file(&bad_granule_path).is_err());

        // 9. Backwards granule on EOS page must fail
        let mut back_granule = make_raw_ogg_page(0x02, 0, serial, 0, &[&head]);
        back_granule.extend_from_slice(&make_raw_ogg_page(0x00, 0, serial, 1, &[&tags]));
        back_granule.extend_from_slice(&make_raw_ogg_page(
            0x00,
            960,
            serial,
            2,
            &[valid_2stream_pkt],
        ));
        back_granule.extend_from_slice(&make_raw_ogg_page(
            0x04,
            500,
            serial,
            3,
            &[valid_2stream_pkt],
        ));
        let back_path = dir.join("back_granule.ogg");
        fs::write(&back_path, &back_granule).unwrap();
        assert!(validate_ogg_opus_file(&back_path).is_err());

        // 10. EOS granule <= pre_skip (zero playable samples) must fail
        let mut zero_play = make_raw_ogg_page(0x02, 0, serial, 0, &[&head]);
        zero_play.extend_from_slice(&make_raw_ogg_page(0x00, 0, serial, 1, &[&tags]));
        zero_play.extend_from_slice(&make_raw_ogg_page(0x04, 120, serial, 2, &[valid_2stream_pkt]));
        let zero_play_path = dir.join("zero_playable.ogg");
        fs::write(&zero_play_path, &zero_play).unwrap();
        assert!(validate_ogg_opus_file(&zero_play_path).is_err());

        // Sanity check: well-formed 2-stream synthetic Ogg Opus passes
        let mut good_synth = make_raw_ogg_page(0x02, 0, serial, 0, &[&head]);
        good_synth.extend_from_slice(&make_raw_ogg_page(0x00, 0, serial, 1, &[&tags]));
        good_synth.extend_from_slice(&make_raw_ogg_page(
            0x04,
            960,
            serial,
            2,
            &[valid_2stream_pkt],
        ));
        let good_path = dir.join("good_synth.ogg");
        fs::write(&good_path, &good_synth).unwrap();
        validate_ogg_opus_file(&good_path).unwrap();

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
