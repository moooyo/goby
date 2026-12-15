pub mod cancel;
pub mod dispatch;
pub mod wire;

pub use cancel::CancelState;
pub use dispatch::{
    emit_job_done, emit_job_error, emit_ready, resolve_idle_vram_ttl, run_helper_main,
    split_job_fds, DispatchOutcome, HelperHandler, PendingJob, ReadyInfo, SingleSlotDispatcher,
    CONTROL_FD, DEFAULT_IDLE_VRAM_TTL_SECS,
};
pub use wire::{
    ignore_sigpipe, parse_transcode_spec, read_ctrl_message, ControlWriter, HelloPayload,
    IncomingMessage, JobResult, JobStartPayload, OutgoingMessage, SegmentWindow,
    SocketControlWriter, WireError, MAX_CONTROL_FRAME_BYTES, MAX_CTRL_FDS,
};
