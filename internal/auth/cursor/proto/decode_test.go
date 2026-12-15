package proto

import (
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// TestDecodeAgentServerMessagePreservesExecRequestOverTrailingInteractionUpdate
// guards the co-threaded frame case: an exec/KV request decoded earlier in the
// same frame must not be clobbered by a trailing InteractionUpdate, otherwise
// the server request never receives its inline reply and the stream hangs.
func TestDecodeAgentServerMessagePreservesExecRequestOverTrailingInteractionUpdate(t *testing.T) {
	// ExecServerMessage: ESM_Id=7, ESM_ExecId="exec-1", ESM_RequestContextArgs=empty.
	execMsg := protowire.AppendTag(nil, ESM_Id, protowire.VarintType)
	execMsg = protowire.AppendVarint(execMsg, 7)
	execMsg = protowire.AppendTag(execMsg, ESM_ExecId, protowire.BytesType)
	execMsg = protowire.AppendString(execMsg, "exec-1")
	execMsg = protowire.AppendTag(execMsg, ESM_RequestContextArgs, protowire.BytesType)
	execMsg = protowire.AppendBytes(execMsg, nil)

	// InteractionUpdate: TextDelta(text="hi") nested at IU_TextDelta / TDU_Text.
	textDelta := protowire.AppendTag(nil, TDU_Text, protowire.BytesType)
	textDelta = protowire.AppendString(textDelta, "hi")
	interaction := protowire.AppendTag(nil, IU_TextDelta, protowire.BytesType)
	interaction = protowire.AppendBytes(interaction, textDelta)

	// AgentServerMessage with both fields; exec request comes first.
	frame := protowire.AppendTag(nil, ASM_ExecServerMessage, protowire.BytesType)
	frame = protowire.AppendBytes(frame, execMsg)
	frame = protowire.AppendTag(frame, ASM_InteractionUpdate, protowire.BytesType)
	frame = protowire.AppendBytes(frame, interaction)

	msg, err := DecodeAgentServerMessage(frame)
	if err != nil {
		t.Fatalf("DecodeAgentServerMessage() error = %v", err)
	}
	if msg.Type != ServerMsgExecRequestCtx {
		t.Fatalf("msg.Type = %v, want ServerMsgExecRequestCtx", msg.Type)
	}
	if msg.ExecMsgId != 7 || msg.ExecId != "exec-1" {
		t.Fatalf("exec request lost: msgId=%d execId=%q", msg.ExecMsgId, msg.ExecId)
	}
}

// TestDecodeAgentServerMessageInteractionUpdateStillDecoded verifies the guard
// only suppresses InteractionUpdate when a reply-required request is present.
func TestDecodeAgentServerMessageInteractionUpdateStillDecoded(t *testing.T) {
	textDelta := protowire.AppendTag(nil, TDU_Text, protowire.BytesType)
	textDelta = protowire.AppendString(textDelta, "hi")
	interaction := protowire.AppendTag(nil, IU_TextDelta, protowire.BytesType)
	interaction = protowire.AppendBytes(interaction, textDelta)

	frame := protowire.AppendTag(nil, ASM_InteractionUpdate, protowire.BytesType)
	frame = protowire.AppendBytes(frame, interaction)

	msg, err := DecodeAgentServerMessage(frame)
	if err != nil {
		t.Fatalf("DecodeAgentServerMessage() error = %v", err)
	}
	if msg.Type != ServerMsgTextDelta || msg.Text != "hi" {
		t.Fatalf("msg = {type:%v text:%q}, want TextDelta \"hi\"", msg.Type, msg.Text)
	}
}

func TestDecodeAgentServerMessagePreservesInteractionQueryAndExecOverCheckpoint(t *testing.T) {
	query := protowire.AppendTag(nil, IQ_Id, protowire.VarintType)
	query = protowire.AppendVarint(query, 42)
	query = protowire.AppendTag(query, IQ_WebSearch, protowire.BytesType)
	query = protowire.AppendBytes(query, nil)

	textDelta := protowire.AppendTag(nil, TDU_Text, protowire.BytesType)
	textDelta = protowire.AppendString(textDelta, "searching...")
	interaction := protowire.AppendTag(nil, IU_TextDelta, protowire.BytesType)
	interaction = protowire.AppendBytes(interaction, textDelta)

	frame := protowire.AppendTag(nil, ASM_InteractionQuery, protowire.BytesType)
	frame = protowire.AppendBytes(frame, query)
	frame = protowire.AppendTag(frame, ASM_InteractionUpdate, protowire.BytesType)
	frame = protowire.AppendBytes(frame, interaction)
	frame = protowire.AppendTag(frame, ASM_ConversationCheckpoint, protowire.BytesType)
	frame = protowire.AppendBytes(frame, []byte("ckpt-bytes"))

	msg, err := DecodeAgentServerMessage(frame)
	if err != nil {
		t.Fatalf("DecodeAgentServerMessage() error = %v", err)
	}
	if msg.Type != ServerMsgInteractionQuery || msg.InteractionQueryId != 42 || !msg.InteractionQueryWebSearch {
		t.Fatalf("msg = %+v, want ServerMsgInteractionQuery id=42 webSearch=true", msg)
	}

	// ExecServerMessage followed by ConversationCheckpoint must also preserve Exec.
	execMsg := protowire.AppendTag(nil, ESM_Id, protowire.VarintType)
	execMsg = protowire.AppendVarint(execMsg, 9)
	execMsg = protowire.AppendTag(execMsg, ESM_RequestContextArgs, protowire.BytesType)
	execMsg = protowire.AppendBytes(execMsg, nil)

	execFrame := protowire.AppendTag(nil, ASM_ExecServerMessage, protowire.BytesType)
	execFrame = protowire.AppendBytes(execFrame, execMsg)
	execFrame = protowire.AppendTag(execFrame, ASM_ConversationCheckpoint, protowire.BytesType)
	execFrame = protowire.AppendBytes(execFrame, []byte("ckpt-2"))

	msg2, err := DecodeAgentServerMessage(execFrame)
	if err != nil {
		t.Fatalf("DecodeAgentServerMessage(exec+ckpt) error = %v", err)
	}
	if msg2.Type != ServerMsgExecRequestCtx || msg2.ExecMsgId != 9 {
		t.Fatalf("msg2 = %+v, want ServerMsgExecRequestCtx id=9", msg2)
	}
}

func TestDecodeAgentServerMessagesReturnsAllCopackedSubmessagesWithTurnEndedLast(t *testing.T) {
	turnEnded := protowire.AppendTag(nil, 14, protowire.BytesType)
	turnEnded = protowire.AppendBytes(turnEnded, nil)

	execMsg := protowire.AppendTag(nil, ESM_Id, protowire.VarintType)
	execMsg = protowire.AppendVarint(execMsg, 11)
	execMsg = protowire.AppendTag(execMsg, ESM_RequestContextArgs, protowire.BytesType)
	execMsg = protowire.AppendBytes(execMsg, nil)

	textDelta := protowire.AppendTag(nil, TDU_Text, protowire.BytesType)
	textDelta = protowire.AppendString(textDelta, "hello")
	interaction := protowire.AppendTag(nil, IU_TextDelta, protowire.BytesType)
	interaction = protowire.AppendBytes(interaction, textDelta)

	frame := protowire.AppendTag(nil, ASM_InteractionUpdate, protowire.BytesType)
	frame = protowire.AppendBytes(frame, turnEnded)
	frame = protowire.AppendTag(frame, ASM_ExecServerMessage, protowire.BytesType)
	frame = protowire.AppendBytes(frame, execMsg)
	frame = protowire.AppendTag(frame, ASM_InteractionUpdate, protowire.BytesType)
	frame = protowire.AppendBytes(frame, interaction)
	frame = protowire.AppendTag(frame, ASM_ConversationCheckpoint, protowire.BytesType)
	frame = protowire.AppendBytes(frame, []byte("ckpt-all"))

	msgs, err := DecodeAgentServerMessages(frame)
	if err != nil {
		t.Fatalf("DecodeAgentServerMessages() error = %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("len(msgs) = %d, want 4", len(msgs))
	}
	if msgs[0].Type != ServerMsgExecRequestCtx || msgs[0].ExecMsgId != 11 {
		t.Fatalf("msgs[0] = %+v, want ExecRequestCtx", msgs[0])
	}
	if msgs[1].Type != ServerMsgTextDelta || msgs[1].Text != "hello" {
		t.Fatalf("msgs[1] = %+v, want TextDelta hello", msgs[1])
	}
	if msgs[2].Type != ServerMsgCheckpoint || string(msgs[2].CheckpointData) != "ckpt-all" {
		t.Fatalf("msgs[2] = %+v, want Checkpoint ckpt-all", msgs[2])
	}
	if msgs[3].Type != ServerMsgTurnEnded {
		t.Fatalf("msgs[3] = %+v, want TurnEnded last", msgs[3])
	}
}
