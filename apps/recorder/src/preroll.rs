use anyhow::{Result, bail};

pub const DEFAULT_PREROLL_SECS: u32 = 0;
pub const MAX_PREROLL_MEMORY_BYTES: usize = 4 * 1024 * 1024;
const BYTES_PER_STEREO_I16_FRAME: usize = std::mem::size_of::<i16>() * 2;
const BYTES_PER_ZERO_FILL_FLAG: usize = std::mem::size_of::<u8>();
const BYTES_PER_PREROLL_FRAME: usize = BYTES_PER_STEREO_I16_FRAME + BYTES_PER_ZERO_FILL_FLAG;
pub const MAX_PREROLL_FRAMES: usize = MAX_PREROLL_MEMORY_BYTES / BYTES_PER_PREROLL_FRAME;

const FLAG_MIC_ZERO_FILLED: u8 = 1 << 0;
const FLAG_SYS_ZERO_FILLED: u8 = 1 << 1;

pub struct PreRollBuffer {
    samples: Box<[i16]>,
    zero_fill_flags: Box<[u8]>,
    capacity_frames: usize,
    write_frame: usize,
    len_frames: usize,
}

impl PreRollBuffer {
    pub fn with_capacity_frames(capacity_frames: usize) -> Result<Self> {
        let bytes = capacity_frames
            .checked_mul(BYTES_PER_PREROLL_FRAME)
            .ok_or_else(|| anyhow::anyhow!("pre-roll capacity overflow"))?;
        if bytes > MAX_PREROLL_MEMORY_BYTES {
            bail!(
                "pre-roll buffer size ({bytes} bytes) exceeds hard cap of {MAX_PREROLL_MEMORY_BYTES} bytes"
            );
        }
        let samples = vec![0i16; capacity_frames * 2].into_boxed_slice();
        let zero_fill_flags = vec![0u8; capacity_frames].into_boxed_slice();
        Ok(Self {
            samples,
            zero_fill_flags,
            capacity_frames,
            write_frame: 0,
            len_frames: 0,
        })
    }

    pub fn for_duration(sample_rate: u32, seconds: u32) -> Self {
        let requested_frames = (sample_rate as usize).saturating_mul(seconds as usize);
        let capped_frames = requested_frames.min(MAX_PREROLL_FRAMES);
        Self::with_capacity_frames(capped_frames)
            .expect("capped pre-roll frames always fit within 4 MB hard cap")
    }

    #[inline]
    pub fn push_stereo_frame_with_flags(
        &mut self,
        left: i16,
        right: i16,
        mic_zero_filled: bool,
        sys_zero_filled: bool,
    ) {
        if self.capacity_frames == 0 {
            return;
        }
        let frame_idx = self.write_frame;
        let idx = frame_idx * 2;
        self.samples[idx] = left;
        self.samples[idx + 1] = right;
        let mut flags = 0u8;
        if mic_zero_filled {
            flags |= FLAG_MIC_ZERO_FILLED;
        }
        if sys_zero_filled {
            flags |= FLAG_SYS_ZERO_FILLED;
        }
        self.zero_fill_flags[frame_idx] = flags;
        self.write_frame = (frame_idx + 1) % self.capacity_frames;
        if self.len_frames < self.capacity_frames {
            self.len_frames += 1;
        }
    }

    #[cfg(test)]
    #[inline]
    pub fn push_stereo_frame(&mut self, left: i16, right: i16) {
        self.push_stereo_frame_with_flags(left, right, false, false);
    }

    pub fn push_silence_frames(&mut self, count: usize) {
        if self.capacity_frames == 0 || count == 0 {
            return;
        }
        if count >= self.capacity_frames {
            self.samples.fill(0);
            self.zero_fill_flags
                .fill(FLAG_MIC_ZERO_FILLED | FLAG_SYS_ZERO_FILLED);
            self.write_frame = 0;
            self.len_frames = self.capacity_frames;
            return;
        }
        for _ in 0..count {
            self.push_stereo_frame_with_flags(0, 0, true, true);
        }
    }

    #[cfg(test)]
    pub fn push_interleaved(&mut self, interleaved: &[i16]) {
        if self.capacity_frames == 0 {
            return;
        }
        for &[left, right] in interleaved.as_chunks::<2>().0 {
            self.push_stereo_frame(left, right);
        }
    }

    pub fn drain_into_with_flags<E>(
        &mut self,
        mut sink: impl FnMut(i16, i16, bool, bool) -> std::result::Result<(), E>,
    ) -> std::result::Result<usize, E> {
        if self.len_frames == 0 || self.capacity_frames == 0 {
            self.clear();
            return Ok(0);
        }

        let start_frame = if self.len_frames < self.capacity_frames {
            0
        } else {
            self.write_frame
        };
        let total = self.len_frames;
        let first_len = (self.capacity_frames - start_frame).min(total);
        let second_len = total - first_len;

        let mut drained = 0usize;
        for frame_idx in start_frame..start_frame + first_len {
            let idx = frame_idx * 2;
            let flags = self.zero_fill_flags[frame_idx];
            if let Err(err) = sink(
                self.samples[idx],
                self.samples[idx + 1],
                (flags & FLAG_MIC_ZERO_FILLED) != 0,
                (flags & FLAG_SYS_ZERO_FILLED) != 0,
            ) {
                self.clear();
                return Err(err);
            }
            drained += 1;
        }
        for frame_idx in 0..second_len {
            let idx = frame_idx * 2;
            let flags = self.zero_fill_flags[frame_idx];
            if let Err(err) = sink(
                self.samples[idx],
                self.samples[idx + 1],
                (flags & FLAG_MIC_ZERO_FILLED) != 0,
                (flags & FLAG_SYS_ZERO_FILLED) != 0,
            ) {
                self.clear();
                return Err(err);
            }
            drained += 1;
        }

        self.clear();
        Ok(drained)
    }

    #[cfg(test)]
    pub fn drain_into<E>(
        &mut self,
        mut sink: impl FnMut(i16, i16) -> std::result::Result<(), E>,
    ) -> std::result::Result<usize, E> {
        self.drain_into_with_flags(|left, right, _, _| sink(left, right))
    }

    pub fn clear(&mut self) {
        self.write_frame = 0;
        self.len_frames = 0;
    }

    pub fn frame_count(&self) -> usize {
        self.len_frames
    }

    pub fn capacity_frames(&self) -> usize {
        self.capacity_frames
    }

    pub fn memory_bytes(&self) -> usize {
        self.samples.len() * std::mem::size_of::<i16>()
            + self.zero_fill_flags.len() * std::mem::size_of::<u8>()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn default_preroll_disabled_allocates_zero_frames() {
        assert_eq!(DEFAULT_PREROLL_SECS, 0);
        let buf = PreRollBuffer::for_duration(48_000, DEFAULT_PREROLL_SECS);
        assert_eq!(buf.capacity_frames(), 0);
        assert_eq!(buf.frame_count(), 0);
        assert_eq!(buf.memory_bytes(), 0);
    }

    #[test]
    fn ten_second_48khz_buffer_stays_strictly_under_4mb() {
        let buf = PreRollBuffer::for_duration(48_000, 10);
        assert_eq!(buf.capacity_frames(), 480_000);
        assert_eq!(buf.frame_count(), 0);
        assert_eq!(buf.memory_bytes(), 2_400_000);
        assert!(buf.memory_bytes() <= MAX_PREROLL_MEMORY_BYTES);
    }

    #[test]
    fn hard_cap_prevents_exceeding_4mb_memory() {
        assert!(PreRollBuffer::with_capacity_frames(MAX_PREROLL_FRAMES + 1).is_err());
        let capped = PreRollBuffer::for_duration(384_000, 30);
        assert_eq!(capped.capacity_frames(), MAX_PREROLL_FRAMES);
        assert!(capped.memory_bytes() <= MAX_PREROLL_MEMORY_BYTES);
    }

    #[test]
    fn wrap_around_drains_exact_chronological_tail_with_zero_loss_or_duplication() {
        let mut buf = PreRollBuffer::with_capacity_frames(5).unwrap();
        let initial_ptr = buf.samples.as_ptr();

        for i in 1i16..=12 {
            buf.push_stereo_frame(i, -i);
        }
        assert_eq!(buf.samples.as_ptr(), initial_ptr);
        assert_eq!(buf.frame_count(), 5);

        let mut drained = Vec::new();
        let count = buf
            .drain_into(|l, r| -> Result<()> {
                drained.push((l, r));
                Ok(())
            })
            .unwrap();
        assert_eq!(count, 5);
        assert_eq!(buf.frame_count(), 0);
        assert_eq!(drained, vec![(8, -8), (9, -9), (10, -10), (11, -11), (12, -12)]);

        buf.push_interleaved(&[100, -100, 101, -101, 102, -102]);
        assert_eq!(buf.frame_count(), 3);
        let mut second = Vec::new();
        let count2 = buf
            .drain_into(|l, r| -> Result<()> {
                second.push((l, r));
                Ok(())
            })
            .unwrap();
        assert_eq!(count2, 3);
        assert_eq!(second, vec![(100, -100), (101, -101), (102, -102)]);
    }

    #[test]
    fn clear_resets_ring_without_reallocating() {
        let mut buf = PreRollBuffer::with_capacity_frames(4).unwrap();
        let ptr = buf.samples.as_ptr();
        buf.push_interleaved(&[1, 2, 3, 4, 5, 6]);
        assert_eq!(buf.frame_count(), 3);
        buf.clear();
        assert_eq!(buf.frame_count(), 0);
        assert_eq!(buf.samples.as_ptr(), ptr);
    }

    #[test]
    fn zero_fill_flags_track_only_retained_frames_across_wrap_around() {
        let mut buf = PreRollBuffer::with_capacity_frames(4).unwrap();
        buf.push_stereo_frame_with_flags(0, 10, true, false);
        buf.push_stereo_frame_with_flags(1, 0, false, true);
        buf.push_stereo_frame_with_flags(2, 20, false, false);
        buf.push_silence_frames(2);

        let mut drained = Vec::new();
        let count = buf
            .drain_into_with_flags(|l, r, mic_z, sys_z| -> Result<()> {
                drained.push((l, r, mic_z, sys_z));
                Ok(())
            })
            .unwrap();
        assert_eq!(count, 4);
        assert_eq!(
            drained,
            vec![
                (1, 0, false, true),
                (2, 20, false, false),
                (0, 0, true, true),
                (0, 0, true, true),
            ]
        );
    }
}
