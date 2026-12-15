package proto

import (
	"encoding/hex"
	"fmt"

	log "github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protowire"
)

// ServerMessageType identifies the kind of decoded server message.
type ServerMessageType int

const (
	ServerMsgUnknown             ServerMessageType = iota
	ServerMsgTextDelta                             // Text content delta
	ServerMsgThinkingDelta                         // Thinking/reasoning delta
	ServerMsgThinkingCompleted                     // Thinking completed
	ServerMsgKvGetBlob                             // Server wants a blob
	ServerMsgKvSetBlob                             // Server wants to store a blob
	ServerMsgExecRequestCtx                        // Server requests context (tools, etc.)
	ServerMsgExecMcpArgs                           // Server wants MCP tool execution
	ServerMsgExecShellArgs                         // Rejected: shell command
	ServerMsgExecReadArgs                          // Rejected: file read
	ServerMsgExecWriteArgs                         // Rejected: file write
	ServerMsgExecDeleteArgs                        // Rejected: file delete
	ServerMsgExecLsArgs                            // Rejected: directory listing
	ServerMsgExecGrepArgs                          // Rejected: grep search
	ServerMsgExecFetchArgs                         // Rejected: HTTP fetch
	ServerMsgExecDiagnostics                       // Respond with empty diagnostics
	ServerMsgExecShellStream                       // Rejected: shell stream
	ServerMsgExecBgShellSpawn                      // Rejected: background shell
	ServerMsgExecWriteShellStdin                   // Rejected: write shell stdin
	ServerMsgExecOther                             // Other exec types (respond with empty)
	ServerMsgInteractionQuery                      // Server asks for approval (e.g. web search)
	ServerMsgTurnEnded                             // Turn has ended (no more output)
	ServerMsgHeartbeat                             // Server heartbeat
	ServerMsgTokenDelta                            // Token usage delta
	ServerMsgCheckpoint                            // Conversation checkpoint update
)

// DecodedServerMessage holds parsed data from an AgentServerMessage.
type DecodedServerMessage struct {
	Type ServerMessageType

	// For text/thinking deltas
	Text string

	// For KV messages
	KvId     uint32
	BlobId   []byte // hex-encoded blob ID
	BlobData []byte // for setBlobArgs

	// For exec messages
	ExecMsgId uint32
	ExecId    string

	// For MCP args
	McpToolName   string
	McpToolCallId string
	McpArgs       map[string][]byte // arg name -> protobuf-encoded value

	// For rejection context
	Path             string
	Command          string
	WorkingDirectory string
	Url              string

	// For other exec - the raw field number for building a response
	ExecFieldNumber int

	// For TokenDeltaUpdate
	TokenDelta int64

	// For InteractionQuery (server-initiated approval prompts, e.g. web search)
	InteractionQueryId        uint32
	InteractionQueryWebSearch bool

	// For TurnEndedUpdate token counters. Newer upstream generations report
	// real per-turn usage here; the embedded descriptor generation does not,
	// so counters stay zero and callers must treat zero as "not reported".
	HasTurnTokens        bool
	TurnInputTokens      int64
	TurnOutputTokens     int64
	TurnCacheReadTokens  int64
	TurnCacheWriteTokens int64
	TurnReasoningTokens  int64

	// For conversation checkpoint update (raw bytes, not decoded)
	CheckpointData []byte
}

// isReplyRequiredType reports whether the decoded message type carries a
// server request that must receive an inline client reply.
func isReplyRequiredType(t ServerMessageType) bool {
	switch t {
	case ServerMsgKvGetBlob, ServerMsgKvSetBlob,
		ServerMsgExecRequestCtx, ServerMsgExecMcpArgs,
		ServerMsgExecShellArgs, ServerMsgExecReadArgs, ServerMsgExecWriteArgs,
		ServerMsgExecDeleteArgs, ServerMsgExecLsArgs, ServerMsgExecGrepArgs,
		ServerMsgExecFetchArgs, ServerMsgExecDiagnostics, ServerMsgExecShellStream,
		ServerMsgExecBgShellSpawn, ServerMsgExecWriteShellStdin, ServerMsgExecOther,
		ServerMsgInteractionQuery:
		return true
	}
	return false
}

// DecodeAgentServerMessages parses an AgentServerMessage and returns every
// meaningful submessage packed into the frame. Any ServerMsgTurnEnded is placed
// last so callers service co-packed reply-required requests, deltas, and
// checkpoints before terminating the turn.
func DecodeAgentServerMessages(data []byte) ([]*DecodedServerMessage, error) {
	var msgs []*DecodedServerMessage
	var turnEnded []*DecodedServerMessage

	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return append(msgs, turnEnded...), fmt.Errorf("invalid tag")
		}
		data = data[n:]

		switch typ {
		case protowire.BytesType:
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return append(msgs, turnEnded...), fmt.Errorf("invalid bytes field %d", num)
			}
			data = data[n:]

			// Debug: log top-level ASM fields
			log.Debugf("DecodeAgentServerMessage: found ASM field %d, len=%d", num, len(val))

			item := &DecodedServerMessage{Type: ServerMsgUnknown}
			switch num {
			case ASM_InteractionUpdate:
				log.Debugf("DecodeAgentServerMessage: calling decodeInteractionUpdate")
				decodeInteractionUpdate(val, item)
			case ASM_ExecServerMessage:
				log.Debugf("DecodeAgentServerMessage: calling decodeExecServerMessage")
				decodeExecServerMessage(val, item)
			case ASM_KvServerMessage:
				decodeKvServerMessage(val, item)
			case ASM_ConversationCheckpoint:
				item.Type = ServerMsgCheckpoint
				item.CheckpointData = append([]byte(nil), val...) // copy raw bytes
				log.Debugf("DecodeAgentServerMessage: captured checkpoint %d bytes", len(val))
			case ASM_InteractionQuery:
				decodeInteractionQuery(val, item)
			}
			if item.Type == ServerMsgUnknown {
				continue
			}
			if item.Type == ServerMsgTurnEnded {
				turnEnded = append(turnEnded, item)
			} else {
				msgs = append(msgs, item)
			}

		case protowire.VarintType:
			_, n := protowire.ConsumeVarint(data)
			if n < 0 {
				return append(msgs, turnEnded...), fmt.Errorf("invalid varint field %d", num)
			}
			data = data[n:]

		default:
			// Skip unknown wire types
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return append(msgs, turnEnded...), fmt.Errorf("invalid field %d", num)
			}
			data = data[n:]
		}
	}

	return append(msgs, turnEnded...), nil
}

// DecodeAgentServerMessage parses an AgentServerMessage and returns a single
// structured message, preferring any reply-required server request over
// co-packed interaction updates or checkpoints. Callers that need all
// co-packed messages should use DecodeAgentServerMessages.
func DecodeAgentServerMessage(data []byte) (*DecodedServerMessage, error) {
	msgs, err := DecodeAgentServerMessages(data)
	if len(msgs) == 0 {
		return &DecodedServerMessage{Type: ServerMsgUnknown}, err
	}
	for _, msg := range msgs {
		if isReplyRequiredType(msg.Type) {
			return msg, err
		}
	}
	return msgs[len(msgs)-1], err
}

func decodeInteractionUpdate(data []byte, msg *DecodedServerMessage) {
	log.Debugf("decodeInteractionUpdate: input len=%d, hex=%x", len(data), data)
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			log.Debugf("decodeInteractionUpdate: invalid tag, remaining=%x", data)
			return
		}
		data = data[n:]
		log.Debugf("decodeInteractionUpdate: field=%d wire=%d remaining=%d bytes", num, typ, len(data))

		if typ == protowire.BytesType {
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				log.Debugf("decodeInteractionUpdate: invalid bytes field %d", num)
				return
			}
			data = data[n:]
			log.Debugf("decodeInteractionUpdate: field %d content len=%d, first 20 bytes: %x", num, len(val), val[:min(20, len(val))])

			switch num {
			case IU_TextDelta:
				msg.Type = ServerMsgTextDelta
				msg.Text = decodeStringField(val, TDU_Text)
				log.Debugf("decodeInteractionUpdate: TextDelta text=%q", msg.Text)
			case IU_ThinkingDelta:
				msg.Type = ServerMsgThinkingDelta
				msg.Text = decodeStringField(val, TKD_Text)
				log.Debugf("decodeInteractionUpdate: ThinkingDelta text=%q", msg.Text)
			case IU_ThinkingCompleted:
				msg.Type = ServerMsgThinkingCompleted
				log.Debugf("decodeInteractionUpdate: ThinkingCompleted")
			case 2:
				// tool_call_started - ignore but log
				log.Debugf("decodeInteractionUpdate: ToolCallStarted (ignored)")
			case 3:
				// tool_call_completed - ignore but log
				log.Debugf("decodeInteractionUpdate: ToolCallCompleted (ignored)")
			case 8:
				// token_delta - extract token count
				msg.Type = ServerMsgTokenDelta
				msg.TokenDelta = decodeVarintField(val, 1)
				log.Debugf("decodeInteractionUpdate: TokenDeltaUpdate tokens=%d", msg.TokenDelta)
			case 13:
				// heartbeat from server
				msg.Type = ServerMsgHeartbeat
			case 14:
				// turn_ended - critical: model finished generating. Newer
				// generations embed real token counters in the payload.
				msg.Type = ServerMsgTurnEnded
				msg.HasTurnTokens = true
				msg.TurnInputTokens = decodeVarintField(val, TEU_InputTokens)
				msg.TurnOutputTokens = decodeVarintField(val, TEU_OutputTokens)
				msg.TurnCacheReadTokens = decodeVarintField(val, TEU_CacheRead)
				msg.TurnCacheWriteTokens = decodeVarintField(val, TEU_CacheWrite)
				msg.TurnReasoningTokens = decodeVarintField(val, TEU_ReasoningTokens)
				log.Debugf("decodeInteractionUpdate: TurnEndedUpdate in=%d out=%d cacheRead=%d cacheWrite=%d reasoning=%d",
					msg.TurnInputTokens, msg.TurnOutputTokens, msg.TurnCacheReadTokens, msg.TurnCacheWriteTokens, msg.TurnReasoningTokens)
			case 16:
				// step_started - ignore
				log.Debugf("decodeInteractionUpdate: StepStartedUpdate (ignored)")
			case 17:
				// step_completed - ignore
				log.Debugf("decodeInteractionUpdate: StepCompletedUpdate (ignored)")
			default:
				log.Debugf("decodeInteractionUpdate: unknown field %d", num)
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return
			}
			data = data[n:]
		}
	}
}

func decodeInteractionQuery(data []byte, msg *DecodedServerMessage) {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return
		}
		data = data[n:]

		switch typ {
		case protowire.VarintType:
			val, n := protowire.ConsumeVarint(data)
			if n < 0 {
				return
			}
			data = data[n:]
			if num == IQ_Id {
				msg.InteractionQueryId = uint32(val)
			}

		case protowire.BytesType:
			_, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return
			}
			data = data[n:]
			if num == IQ_WebSearch {
				// Presence of the query is enough to answer it; the args
				// (search terms) are chosen server-side.
				msg.Type = ServerMsgInteractionQuery
				msg.InteractionQueryWebSearch = true
			}

		default:
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return
			}
			data = data[n:]
		}
	}
}

func decodeKvServerMessage(data []byte, msg *DecodedServerMessage) {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return
		}
		data = data[n:]

		switch typ {
		case protowire.VarintType:
			val, n := protowire.ConsumeVarint(data)
			if n < 0 {
				return
			}
			data = data[n:]
			if num == KSM_Id {
				msg.KvId = uint32(val)
			}

		case protowire.BytesType:
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return
			}
			data = data[n:]

			switch num {
			case KSM_GetBlobArgs:
				msg.Type = ServerMsgKvGetBlob
				msg.BlobId = decodeBytesField(val, GBA_BlobId)
			case KSM_SetBlobArgs:
				msg.Type = ServerMsgKvSetBlob
				decodeSetBlobArgs(val, msg)
			}

		default:
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return
			}
			data = data[n:]
		}
	}
}

func decodeSetBlobArgs(data []byte, msg *DecodedServerMessage) {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return
		}
		data = data[n:]

		if typ == protowire.BytesType {
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return
			}
			data = data[n:]
			switch num {
			case SBA_BlobId:
				msg.BlobId = val
			case SBA_BlobData:
				msg.BlobData = val
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return
			}
			data = data[n:]
		}
	}
}

func decodeExecServerMessage(data []byte, msg *DecodedServerMessage) {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return
		}
		data = data[n:]

		switch typ {
		case protowire.VarintType:
			val, n := protowire.ConsumeVarint(data)
			if n < 0 {
				return
			}
			data = data[n:]
			if num == ESM_Id {
				msg.ExecMsgId = uint32(val)
				log.Debugf("decodeExecServerMessage: ESM_Id = %d", val)
			}

		case protowire.BytesType:
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return
			}
			data = data[n:]

			// Debug: log all fields found in ExecServerMessage
			log.Debugf("decodeExecServerMessage: found field %d, len=%d, first 20 bytes: %x", num, len(val), val[:min(20, len(val))])

			switch num {
			case ESM_ExecId:
				msg.ExecId = string(val)
				log.Debugf("decodeExecServerMessage: ESM_ExecId = %q", msg.ExecId)
			case ESM_RequestContextArgs:
				msg.Type = ServerMsgExecRequestCtx
			case ESM_McpArgs:
				msg.Type = ServerMsgExecMcpArgs
				decodeMcpArgs(val, msg)
			case ESM_ShellArgs:
				msg.Type = ServerMsgExecShellArgs
				decodeShellArgs(val, msg)
			case ESM_ShellStreamArgs:
				msg.Type = ServerMsgExecShellStream
				decodeShellArgs(val, msg)
			case ESM_ReadArgs:
				msg.Type = ServerMsgExecReadArgs
				msg.Path = decodeStringField(val, RA_Path)
			case ESM_WriteArgs:
				msg.Type = ServerMsgExecWriteArgs
				msg.Path = decodeStringField(val, WA_Path)
			case ESM_DeleteArgs:
				msg.Type = ServerMsgExecDeleteArgs
				msg.Path = decodeStringField(val, DA_Path)
			case ESM_LsArgs:
				msg.Type = ServerMsgExecLsArgs
				msg.Path = decodeStringField(val, LA_Path)
			case ESM_GrepArgs:
				msg.Type = ServerMsgExecGrepArgs
			case ESM_FetchArgs:
				msg.Type = ServerMsgExecFetchArgs
				msg.Url = decodeStringField(val, FA_Url)
			case ESM_DiagnosticsArgs:
				msg.Type = ServerMsgExecDiagnostics
			case ESM_BackgroundShellSpawn:
				msg.Type = ServerMsgExecBgShellSpawn
				decodeShellArgs(val, msg) // same structure
			case ESM_WriteShellStdinArgs:
				msg.Type = ServerMsgExecWriteShellStdin
			default:
				// Unknown exec types - only set if we haven't identified the type yet
				// (other fields like span_context (19) come after the exec type field)
				if msg.Type == ServerMsgUnknown {
					msg.Type = ServerMsgExecOther
					msg.ExecFieldNumber = int(num)
				}
			}

		default:
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return
			}
			data = data[n:]
		}
	}
}

func decodeMcpArgs(data []byte, msg *DecodedServerMessage) {
	msg.McpArgs = make(map[string][]byte)
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return
		}
		data = data[n:]

		if typ == protowire.BytesType {
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return
			}
			data = data[n:]

			switch num {
			case MCA_Name:
				msg.McpToolName = string(val)
			case MCA_Args:
				// Map entries are encoded as submessages with key=1, value=2
				decodeMapEntry(val, msg.McpArgs)
			case MCA_ToolCallId:
				msg.McpToolCallId = string(val)
			case MCA_ToolName:
				// ToolName takes precedence if present
				if msg.McpToolName == "" || string(val) != "" {
					msg.McpToolName = string(val)
				}
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return
			}
			data = data[n:]
		}
	}
}

func decodeMapEntry(data []byte, m map[string][]byte) {
	var key string
	var value []byte
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return
		}
		data = data[n:]

		if typ == protowire.BytesType {
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return
			}
			data = data[n:]
			if num == 1 {
				key = string(val)
			} else if num == 2 {
				value = append([]byte(nil), val...)
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return
			}
			data = data[n:]
		}
	}
	if key != "" {
		m[key] = value
	}
}

func decodeShellArgs(data []byte, msg *DecodedServerMessage) {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return
		}
		data = data[n:]

		if typ == protowire.BytesType {
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return
			}
			data = data[n:]
			switch num {
			case SHA_Command:
				msg.Command = string(val)
			case SHA_WorkingDirectory:
				msg.WorkingDirectory = string(val)
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return
			}
			data = data[n:]
		}
	}
}

// --- Helper decoders ---

// decodeStringField extracts a string from the first matching field in a submessage.
func decodeStringField(data []byte, targetField protowire.Number) string {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return ""
		}
		data = data[n:]

		if typ == protowire.BytesType {
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return ""
			}
			data = data[n:]
			if num == targetField {
				return string(val)
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return ""
			}
			data = data[n:]
		}
	}
	return ""
}

// decodeBytesField extracts bytes from the first matching field in a submessage.
func decodeBytesField(data []byte, targetField protowire.Number) []byte {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return nil
		}
		data = data[n:]

		if typ == protowire.BytesType {
			val, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return nil
			}
			data = data[n:]
			if num == targetField {
				return append([]byte(nil), val...)
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return nil
			}
			data = data[n:]
		}
	}
	return nil
}

// decodeVarintField extracts an int64 from the first matching varint field in a submessage.
func decodeVarintField(data []byte, targetField protowire.Number) int64 {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return 0
		}
		data = data[n:]
		if typ == protowire.VarintType {
			val, n := protowire.ConsumeVarint(data)
			if n < 0 {
				return 0
			}
			data = data[n:]
			if num == targetField {
				return int64(val)
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return 0
			}
			data = data[n:]
		}
	}
	return 0
}

// BlobIdHex returns the hex string of a blob ID for use as a map key.
func BlobIdHex(blobId []byte) string {
	return hex.EncodeToString(blobId)
}
