//! HydraMedia compressed media routing plane (Etapas 3.0 & 3.2).

pub mod gop_cache;
pub mod hub;
pub mod session;
pub mod types;

pub use gop_cache::GopCache;
pub use hub::{CompressedMediaHub, CompressedSubscriber, ConsumerStats, HubMetrics};
pub use session::{MediaSession, SessionSnapshot};
pub use types::{
    CodecKind, CompressedPacket, DecodedFrame, DropPolicy, MediaTrackKind, PayloadFormat,
    PixelFormat, Timebase,
};
