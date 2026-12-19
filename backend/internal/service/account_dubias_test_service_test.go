//go:build unit

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCollectOpenAIResponsesText(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"12 34 "}`,
		`data: {"type":"response.output_text.delta","delta":"56 78"}`,
		`data: {"type":"response.completed","response":{}}`,
		"",
	}, "\n")
	text, err := collectOpenAIResponsesText(strings.NewReader(stream))
	require.NoError(t, err)
	require.Equal(t, "12 34 56 78", text)
}

func TestCollectOpenAIResponsesTextFallsBackToCompletedPayload(t *testing.T) {
	stream := `data: {"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"99 100"}]}]}}` + "\n"
	text, err := collectOpenAIResponsesText(strings.NewReader(stream))
	require.NoError(t, err)
	require.Equal(t, "99 100", text)
}

func TestCollectOpenAIChatCompletionsText(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"11 22 "}}]}`,
		`data: {"choices":[{"delta":{"content":"33"},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")
	text, err := collectOpenAIChatCompletionsText(strings.NewReader(stream))
	require.NoError(t, err)
	require.Equal(t, "11 22 33", text)
}

func TestCreateOpenAIDubiasResponsesPayload(t *testing.T) {
	payload := createOpenAIDubiasResponsesPayload("gpt-5.4", "list numbers", true, false)
	require.Equal(t, "gpt-5.4", payload["model"])
	require.Equal(t, false, payload["store"])
	require.NotEmpty(t, payload["instructions"])
	input := payload["input"].([]map[string]any)
	content := input[0]["content"].([]map[string]any)
	require.Equal(t, "list numbers", content[0]["text"])

	official := createOpenAIDubiasResponsesPayload("gpt-5.4", "list numbers", false, true)
	_, hasInstructions := official["instructions"]
	require.False(t, hasInstructions)
}
