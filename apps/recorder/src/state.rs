use std::fmt;
use thiserror::Error;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RecorderState {
    Idle,
    Recording,
    Sealing,
}

impl fmt::Display for RecorderState {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Idle => f.write_str("idle"),
            Self::Recording => f.write_str("recording"),
            Self::Sealing => f.write_str("sealing"),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Error)]
#[error("invalid recorder state transition: {from} -> {to}")]
pub struct TransitionError {
    pub from: RecorderState,
    pub to: RecorderState,
}

#[derive(Debug, Clone, Copy)]
pub struct StateMachine {
    state: RecorderState,
}

impl Default for StateMachine {
    fn default() -> Self {
        Self::new()
    }
}

impl StateMachine {
    pub fn new() -> Self {
        Self {
            state: RecorderState::Idle,
        }
    }

    pub fn state(&self) -> RecorderState {
        self.state
    }

    pub fn start_recording(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::Idle, RecorderState::Recording)
    }

    pub fn begin_sealing(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::Recording, RecorderState::Sealing)
    }

    pub fn finish_sealing(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::Sealing, RecorderState::Idle)
    }

    fn transition(
        &mut self,
        expected: RecorderState,
        next: RecorderState,
    ) -> Result<(), TransitionError> {
        if self.state != expected {
            return Err(TransitionError {
                from: self.state,
                to: next,
            });
        }
        self.state = next;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn valid_full_lifecycle_is_repeatable() {
        let mut sm = StateMachine::new();
        assert_eq!(sm.state(), RecorderState::Idle);

        for _ in 0..3 {
            sm.start_recording().unwrap();
            assert_eq!(sm.state(), RecorderState::Recording);

            sm.begin_sealing().unwrap();
            assert_eq!(sm.state(), RecorderState::Sealing);

            sm.finish_sealing().unwrap();
            assert_eq!(sm.state(), RecorderState::Idle);
        }
    }

    #[test]
    fn rejects_invalid_transitions_without_mutating_state() {
        let mut sm = StateMachine::new();

        assert_eq!(
            sm.begin_sealing(),
            Err(TransitionError {
                from: RecorderState::Idle,
                to: RecorderState::Sealing,
            })
        );
        assert_eq!(
            sm.finish_sealing(),
            Err(TransitionError {
                from: RecorderState::Idle,
                to: RecorderState::Idle,
            })
        );
        assert_eq!(sm.state(), RecorderState::Idle);

        sm.start_recording().unwrap();
        assert_eq!(
            sm.start_recording(),
            Err(TransitionError {
                from: RecorderState::Recording,
                to: RecorderState::Recording,
            })
        );
        assert_eq!(
            sm.finish_sealing(),
            Err(TransitionError {
                from: RecorderState::Recording,
                to: RecorderState::Idle,
            })
        );
        assert_eq!(sm.state(), RecorderState::Recording);

        sm.begin_sealing().unwrap();
        assert_eq!(
            sm.start_recording(),
            Err(TransitionError {
                from: RecorderState::Sealing,
                to: RecorderState::Recording,
            })
        );
        assert_eq!(
            sm.begin_sealing(),
            Err(TransitionError {
                from: RecorderState::Sealing,
                to: RecorderState::Sealing,
            })
        );
        assert_eq!(sm.state(), RecorderState::Sealing);
    }
}
