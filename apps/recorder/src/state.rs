use std::fmt;
use thiserror::Error;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RecorderState {
    Idle,
    StandbyPreRoll,
    Recording,
    RecoveringTap,
    Sealing,
}

impl fmt::Display for RecorderState {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Idle => f.write_str("idle"),
            Self::StandbyPreRoll => f.write_str("standby_preroll"),
            Self::Recording => f.write_str("recording"),
            Self::RecoveringTap => f.write_str("recovering_tap"),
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

    pub fn enter_standby(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::Idle, RecorderState::StandbyPreRoll)
    }

    pub fn exit_standby(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::StandbyPreRoll, RecorderState::Idle)
    }

    pub fn promote_to_recording(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::StandbyPreRoll, RecorderState::Recording)
    }

    pub fn start_recording(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::Idle, RecorderState::Recording)
    }

    pub fn begin_tap_recovery(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::Recording, RecorderState::RecoveringTap)
    }

    pub fn finish_tap_recovery(&mut self) -> Result<(), TransitionError> {
        self.transition(RecorderState::RecoveringTap, RecorderState::Recording)
    }

    pub fn begin_sealing(&mut self) -> Result<(), TransitionError> {
        match self.state {
            RecorderState::Recording | RecorderState::RecoveringTap => {
                self.state = RecorderState::Sealing;
                Ok(())
            }
            from => Err(TransitionError {
                from,
                to: RecorderState::Sealing,
            }),
        }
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

            sm.begin_tap_recovery().unwrap();
            assert_eq!(sm.state(), RecorderState::RecoveringTap);

            sm.finish_tap_recovery().unwrap();
            assert_eq!(sm.state(), RecorderState::Recording);

            sm.begin_sealing().unwrap();
            assert_eq!(sm.state(), RecorderState::Sealing);

            sm.finish_sealing().unwrap();
            assert_eq!(sm.state(), RecorderState::Idle);
        }
    }

    #[test]
    fn sealing_from_recovering_tap_succeeds_cleanly() {
        let mut sm = StateMachine::new();
        sm.start_recording().unwrap();
        sm.begin_tap_recovery().unwrap();
        assert_eq!(sm.state(), RecorderState::RecoveringTap);

        sm.begin_sealing().unwrap();
        assert_eq!(sm.state(), RecorderState::Sealing);

        sm.finish_sealing().unwrap();
        assert_eq!(sm.state(), RecorderState::Idle);
    }

    #[test]
    fn standby_preroll_transitions_support_cancel_and_promotion() {
        let mut sm = StateMachine::new();
        assert_eq!(sm.state(), RecorderState::Idle);

        sm.enter_standby().unwrap();
        assert_eq!(sm.state(), RecorderState::StandbyPreRoll);
        assert_eq!(sm.state().to_string(), "standby_preroll");

        assert_eq!(
            sm.enter_standby(),
            Err(TransitionError {
                from: RecorderState::StandbyPreRoll,
                to: RecorderState::StandbyPreRoll,
            })
        );
        assert_eq!(
            sm.start_recording(),
            Err(TransitionError {
                from: RecorderState::StandbyPreRoll,
                to: RecorderState::Recording,
            })
        );
        assert_eq!(
            sm.begin_tap_recovery(),
            Err(TransitionError {
                from: RecorderState::StandbyPreRoll,
                to: RecorderState::RecoveringTap,
            })
        );
        assert_eq!(
            sm.begin_sealing(),
            Err(TransitionError {
                from: RecorderState::StandbyPreRoll,
                to: RecorderState::Sealing,
            })
        );

        sm.exit_standby().unwrap();
        assert_eq!(sm.state(), RecorderState::Idle);

        sm.enter_standby().unwrap();
        sm.promote_to_recording().unwrap();
        assert_eq!(sm.state(), RecorderState::Recording);

        sm.begin_tap_recovery().unwrap();
        sm.finish_tap_recovery().unwrap();
        sm.begin_sealing().unwrap();
        sm.finish_sealing().unwrap();
        assert_eq!(sm.state(), RecorderState::Idle);
    }

    #[test]
    fn rejects_invalid_transitions_without_mutating_state() {
        let mut sm = StateMachine::new();

        assert_eq!(
            sm.begin_tap_recovery(),
            Err(TransitionError {
                from: RecorderState::Idle,
                to: RecorderState::RecoveringTap,
            })
        );
        assert_eq!(
            sm.finish_tap_recovery(),
            Err(TransitionError {
                from: RecorderState::Idle,
                to: RecorderState::Recording,
            })
        );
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
            sm.finish_tap_recovery(),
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

        sm.begin_tap_recovery().unwrap();
        assert_eq!(
            sm.begin_tap_recovery(),
            Err(TransitionError {
                from: RecorderState::RecoveringTap,
                to: RecorderState::RecoveringTap,
            })
        );
        assert_eq!(
            sm.start_recording(),
            Err(TransitionError {
                from: RecorderState::RecoveringTap,
                to: RecorderState::Recording,
            })
        );
        assert_eq!(
            sm.finish_sealing(),
            Err(TransitionError {
                from: RecorderState::RecoveringTap,
                to: RecorderState::Idle,
            })
        );
        assert_eq!(sm.state(), RecorderState::RecoveringTap);

        sm.begin_sealing().unwrap();
        assert_eq!(
            sm.start_recording(),
            Err(TransitionError {
                from: RecorderState::Sealing,
                to: RecorderState::Recording,
            })
        );
        assert_eq!(
            sm.begin_tap_recovery(),
            Err(TransitionError {
                from: RecorderState::Sealing,
                to: RecorderState::RecoveringTap,
            })
        );
        assert_eq!(
            sm.finish_tap_recovery(),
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
