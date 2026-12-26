package chat

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestPromptSuggestionContextIncludesOnlyEightRecentTextMessages(t *testing.T) {
	messages := []domain.ConversationMessage{{Role: domain.MessageRoleUser, Text: "old context"}}
	for range 8 {
		messages = append(messages, domain.ConversationMessage{Role: domain.MessageRoleAssistant, Text: strings.Repeat("界", 4000)})
	}
	messages = append(messages, domain.ConversationMessage{Role: domain.MessageRole("system"), Text: "system context"})
	transcript := promptSuggestionContext(messages, nil)
	if strings.Contains(transcript, "old context") || strings.Contains(transcript, "system context") ||
		strings.Count(transcript, "assistant: ") != 8 || !utf8.ValidString(transcript) || utf8.RuneCountInString(transcript) > 7*(2048+15)+4000+15 {
		t.Fatalf("context was not bounded: runes=%d", utf8.RuneCountInString(transcript))
	}
}
