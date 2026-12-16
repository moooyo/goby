pub mod cancel;
pub mod dispatch;
pub mod slab;
pub mod wire;

pub use cancel::CancelState;
pub use dispatch::{
    emit_job_done, emit_job_error, emit_ready, resolve_idle_vram_ttl, run_worker_main,
    split_job_fds, ConcurrentDispatcher, DispatchOutcome, DispatchPolicy, HelperHandler,
    PendingJob, ReadyInfo, SingleSlotDispatcher, StatelessJobFn, CONTROL_FD,
    DEFAULT_IDLE_VRAM_TTL_SECS,
};
pub use slab::{JobInput, JobOutput, SlabMapping, SlabOutputWriter, SlabSlice};
pub use wire::{
    deserialize_null_default, ignore_sigpipe, is_seqpacket_socket, parse_raw_spec,
    parse_transcode_spec, read_ctrl_message, ControlWriter, CtrlReader, HelloPayload,
    IncomingMessage, JobResult, JobStartPayload, OutgoingMessage, SegmentWindow, SlabRange,
    SocketControlWriter, WireError, MAX_CONTROL_FRAME_BYTES, MAX_CTRL_FDS,
};
