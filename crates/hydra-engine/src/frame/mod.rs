//! HydraFrame on-demand decode & SHM v2 distribution plane (Etapa 3.3).

pub mod manager;

pub use manager::{FramePipelineHandle, FramePipelineKey, HydraFrameManager, PipelineMetrics};
