use anyhow::{Result, bail};

pub const DEFAULT_PREROLL_SECS: u32 = 10;
pub const MAX_PREROLL_MEMORY_BYTES: usize = 4 * 1024 * 1024;
const BYTES_PER_STEREO_I16_FRAME: usize = std::mem::size_of::<i16>() * 2;
pub const MAX_PREROLL_FRAMES: usize = MAX_PREROLL_MEMORY_BYTES / BYTES_PER_STEREO_I16_FRAME;

pub struct PreRollBuffer {
    samples: Box<[i16]>,
    capacity_frames: usize,
    write_frame: usize,
    len_frames: usize,
}

impl PreRollBuffer {
    pub fn with_capacity_frames(capacity_frames: usize) -> Result<Self> {
        let bytes = capacity_frames
            .checked_mul(BYTES_PER_STEREO_I16_FRAME)
            .ok_or_else(|| anyhow::anyhow!("pre-roll capacity overflow"))?;
        if bytes > MAX_PREROLL_MEMORY_BYTES {
            bail!(
                "pre-roll buffer size ({bytes} bytes) exceeds hard cap of {MAX_PREROLL_MEMORY_BYTES} bytes"
            );
        }
        let samples = vec![0i16; capacity_frames * 2].into_boxed_slice();
        Ok(Self {
            samples,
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
    pub fn push_stereo_frame(&mut self, left: i16, right: i16) {
        if self.capacity_frames == 0 {
            return;
        }
        let idx = self.write_frame * 2;
        self.samples[idx] = left;
        self.samples[idx + 1] = right;
        self.write_frame = (self.write_frame + 1) % self.capacity_frames;
        if self.len_frames < self.capacity_frames {
            self.len_frames += 1;
        }
    }

    pub fn push_interleaved(&mut self, interleaved: &[i16]) {
        if self.capacity_frames == 0 {
            return;
        }
        for &[left, right] in interleaved.as_chunks::<2>().0 {
            self.push_stereo_frame(left, right);
        }
    }

    pub fn drain_into<E>(
        &mut self,
        mut sink: impl FnMut(i16, i16) -> std::result::Result<(), E>,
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
            if let Err(err) = sink(self.samples[idx], self.samples[idx + 1]) {
                self.clear();
                return Err(err);
            }
            drained += 1;
        }
        for frame_idx in 0..second_len {
            let idx = frame_idx * 2;
            if let Err(err) = sink(self.samples[idx], self.samples[idx + 1]) {
                self.clear();
                return Err(err);
            }
            drained += 1;
        }

        self.clear();
        Ok(drained)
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
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn default_ten_second_48khz_buffer_stays_strictly_under_4mb() {
        let buf = PreRollBuffer::for_duration(48_000, DEFAULT_PREROLL_SECS);
        assert_eq!(buf.capacity_frames(), 480_000);
        assert_eq!(buf.frame_count(), 0);
        assert_eq!(buf.memory_bytes(), 1_920_000);
        assert!(buf.memory_bytes() <= MAX_PREROLL_MEMORY_BYTES);
    }

    #[test]
    fn hard_cap_prevents_exceeding_4mb_memory() {
        assert!(PreRollBuffer::with_capacity_frames(MAX_PREROLL_FRAMES + 1).is_err());
        let capped = PreRollBuffer::for_duration(384_000, 30);
        assert_eq!(capped.memory_bytes(), MAX_PREROLL_MEMORY_BYTES);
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
}
