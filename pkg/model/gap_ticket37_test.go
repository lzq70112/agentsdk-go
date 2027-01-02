package model

import (
	"testing"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
	responses "github.com/openai/openai-go/responses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 票 37 / #108：空 user 填充字符两 provider 统一为零宽空格 \u200b。

func TestEmptyUserPlaceholderConstant(t *testing.T) {
	assert.Equal(t, "\u200b", emptyUserPlaceholder)
}

func anthropicUserBlocks(t *testing.T, msgs []Message) []anthropicsdk.ContentBlockParamUnion {
	_, messageParams := convertMessages(msgs, false)
	assert.Len(t, messageParams, 1)
	return messageParams[0].Content
}

func TestAnthropicEmptyUserPaddedWithZeroWidthSpace(t *testing.T) {
	blocks := anthropicUserBlocks(t, []Message{{Role: "user", Content: "   "}})
	assert.Len(t, blocks, 1)
	assert.Equal(t, "\u200b", blockText(blocks[0]))
}

func TestAnthropicFallbackMessagesPlaceholder(t *testing.T) {
	blocks := anthropicUserBlocks(t, nil)
	assert.Len(t, blocks, 1)
	assert.Equal(t, "\u200b", blockText(blocks[0]))
}

func blockText(b anthropicsdk.ContentBlockParamUnion) string {
	if b.OfText != nil {
		return b.OfText.Text
	}
	return ""
}

// 票 37 / #109：openai_responses 非多模态输入须按结构化 items 回放历史，
// assistant/tool 轮不得压平成单字符串静默丢失。
func TestBuildResponsesInputNonMultimodalReplaysHistory(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "Call tool"},
		{Role: "assistant", Content: "I'll call a tool"},
		{Role: "tool", Content: "tool result data"},
		{Role: "user", Content: "thanks"},
	}

	result := buildResponsesInput(msgs)
	require.Len(t, result.OfInputItemList, 4)

	assert.Equal(t, responses.EasyInputMessageRoleUser, result.OfInputItemList[0].OfMessage.Role)
	assert.Equal(t, "Call tool", result.OfInputItemList[0].OfMessage.Content.OfInputItemContentList[0].OfInputText.Text)

	assert.Equal(t, responses.EasyInputMessageRoleAssistant, result.OfInputItemList[1].OfMessage.Role)
	assert.Equal(t, "I'll call a tool", result.OfInputItemList[1].OfMessage.Content.OfInputItemContentList[0].OfInputText.Text)

	// tool 轮映射为 user
	assert.Equal(t, responses.EasyInputMessageRoleUser, result.OfInputItemList[2].OfMessage.Role)
	assert.Equal(t, "tool result data", result.OfInputItemList[2].OfMessage.Content.OfInputItemContentList[0].OfInputText.Text)

	assert.Equal(t, responses.EasyInputMessageRoleUser, result.OfInputItemList[3].OfMessage.Role)
	assert.Equal(t, "thanks", result.OfInputItemList[3].OfMessage.Content.OfInputItemContentList[0].OfInputText.Text)
}
