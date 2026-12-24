package ai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
)

// maxEventBytes is the longest line accepted in a stream.
const maxEventBytes = 1 << 20

// usageReport is how providers state the tokens they counted.
type usageReport struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

func (u *usageReport) valid() bool {
	return u != nil && u.PromptTokens >= 0 && u.CompletionTokens >= 0 && u.PromptTokens+u.CompletionTokens > 0
}

// streamResult is what a stream turned out to contain.
type streamResult struct {
	reported *usageReport // Nil if the stream ended before the provider said.
	guess    int64        // Output tokens in a complete stream, judging by its text.
}

// copyStream passes server-sent events on as they arrive, and calls flush after
// each. It leaves out the usage report unless the client asked for it, because
// many clients do not expect an event without choices.
func copyStream(w io.Writer, flush func() error, r io.Reader, wantsUsage bool) (result streamResult, err error) {
	var chunks, textBytes int64
	defer func() { result.guess = max(chunks, textBytes/bytesPerToken) }()

	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 0, 16<<10), maxEventBytes)
	skipBlank := false
	for lines.Scan() {
		line := lines.Bytes()
		if len(line) == 0 && skipBlank { // The end of an event that was left out.
			skipBlank = false
			continue
		}
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			event := readEvent(data)
			if event.usage.valid() {
				result.reported = event.usage
			}
			if event.choices > 0 {
				chunks++
				textBytes += event.textBytes
			}
			if event.usage != nil && event.choices == 0 && !wantsUsage {
				skipBlank = true
				continue
			}
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			return result, err
		}
		if len(line) == 0 {
			if err := flush(); err != nil {
				return result, err
			}
		}
	}
	return result, lines.Err()
}

type event struct {
	usage     *usageReport
	choices   int
	textBytes int64
}

func readEvent(data []byte) event {
	var chunk struct {
		Usage   *usageReport `json:"usage"`
		Choices []struct {
			Delta map[string]json.RawMessage `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &chunk) != nil {
		return event{} // Such as "[DONE]", which is not JSON.
	}
	e := event{usage: chunk.Usage, choices: len(chunk.Choices)}
	for _, choice := range chunk.Choices {
		for name, value := range choice.Delta { // Text, reasoning or tool calls.
			if name != "role" {
				e.textBytes += int64(len(value))
			}
		}
	}
	return e
}
