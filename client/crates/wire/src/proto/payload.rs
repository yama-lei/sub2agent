use super::*;
use crate::json::JsonError;

macro_rules! payloads {
    ($($kind:ident($body:ty)),* $(,)?) => {
        /// A frame's payload, read by the envelope's type.
        #[derive(Debug, Clone, PartialEq)]
        pub enum Payload {
            $($kind($body),)*
        }

        impl Payload {
            pub fn kind(&self) -> FrameType {
                match self {
                    $(Self::$kind(_) => FrameType::$kind,)*
                }
            }

            pub fn to_envelope(
                &self,
                seq: u64,
                ack: u64,
                id: impl Into<String>,
            ) -> Result<Envelope, JsonError> {
                match self {
                    $(Self::$kind(body) => Envelope::new(FrameType::$kind, seq, ack, id, body),)*
                }
            }
        }

        impl Envelope {
            /// Reads the payload. A missing one and an unknown frame type
            /// are errors; `kind` tells the caller which it is.
            pub fn open(&self) -> Result<Payload, JsonError> {
                let Some(raw) = &self.payload else {
                    return Err(JsonError::new(format!("{:?} frame without payload", self.kind)));
                };
                match &self.kind {
                    $(FrameType::$kind => raw.decode().map(Payload::$kind),)*
                    FrameType::Ack => Err(JsonError::new("an ack has no payload")),
                    FrameType::Other(kind) => {
                        Err(JsonError::new(format!("unknown frame type {}", quote_short(kind))))
                    }
                }
            }
        }
    };
}

payloads! {
    Hello(HelloPayload),
    Welcome(WelcomePayload),
    SyncBundle(SyncBundlePayload),
    Usage(UsagePayload),
    Error(ErrorPayload),
    Close(ClosePayload),
    PtyIn(PtyDataPayload),
    PtyOut(PtyDataPayload),
    PtyResize(PtyResizePayload),
    AcpMsg(AcpMsgPayload),
    McpToolsSync(McpToolsSyncPayload),
    McpCall(McpCallPayload),
    McpResult(McpResultPayload),
    McpCancel(McpCancelPayload),
    TranscriptSync(TranscriptSyncPayload),
    TranscriptUpload(TranscriptUploadPayload),
    ClipReq(ClipReqPayload),
    ClipResp(ClipRespPayload),
    FileStage(FileStagePayload),
    FileStaged(FileStagedPayload),
    MachineHello(MachineHelloPayload),
    MachineReady(MachineReadyPayload),
}
