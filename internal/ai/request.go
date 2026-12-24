package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// allowedFields can be passed on to a provider. Anything else is refused instead
// of ignored, because an unknown field might raise the price of a request.
var allowedFields = map[string]bool{
	"frequency_penalty": true, "logit_bias": true, "logprobs": true, "messages": true,
	"metadata": true, "parallel_tool_calls": true, "presence_penalty": true,
	"reasoning_effort": true, "response_format": true, "seed": true, "stop": true,
	"temperature": true, "tool_choice": true, "tools": true, "top_logprobs": true,
	"top_p": true, "user": true, "verbosity": true,
}

const (
	// bytesPerToken is low on purpose. English has about 4, but other languages
	// have fewer, and a guess that is too small could overspend a budget.
	bytesPerToken = 3
	// tokensPerFile is a rough guess for an image or other attachment.
	tokensPerFile = 1500
)

// chatRequest is a validated request for a chat completion.
type chatRequest struct {
	model string
	// fields are passed on unchanged.
	fields     map[string]json.RawMessage
	maxOutput  int64
	stream     bool
	wantsUsage bool // The client asked for a usage report in the stream.
	inputGuess int64
}

// requestError is safe to show to the client.
type requestError string

func (e requestError) Error() string { return string(e) }

func parseChat(body []byte, outputLimit int64) (*chatRequest, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, requestError("The request body must be a JSON object.")
	}
	req := &chatRequest{fields: fields, maxOutput: outputLimit}

	// take removes a field that the gateway controls, and reads it into target.
	take := func(name string, target any) error {
		raw, ok := fields[name]
		delete(fields, name)
		if !ok || string(bytes.TrimSpace(raw)) == "null" {
			return nil
		}
		if err := json.Unmarshal(raw, target); err != nil {
			return requestError(fmt.Sprintf("%q has the wrong type.", name))
		}
		return nil
	}
	var options struct {
		IncludeUsage bool `json:"include_usage"`
	}
	var maxTokens, maxCompletionTokens *int64
	answers := 1
	for name, target := range map[string]any{
		"model": &req.model, "stream": &req.stream, "stream_options": &options,
		"max_tokens": &maxTokens, "max_completion_tokens": &maxCompletionTokens, "n": &answers,
	} {
		if err := take(name, target); err != nil {
			return nil, err
		}
	}
	req.wantsUsage = options.IncludeUsage

	for name := range fields {
		if !allowedFields[name] {
			return nil, requestError(fmt.Sprintf("%q is not supported by this gateway.", name))
		}
	}
	if answers != 1 {
		return nil, requestError(`"n" must be 1.`)
	}
	for _, limit := range []*int64{maxTokens, maxCompletionTokens} {
		if limit == nil {
			continue
		}
		if *limit < 1 || *limit > outputLimit {
			return nil, requestError(fmt.Sprintf("The longest answer must be between 1 and %d tokens.", outputLimit))
		}
		req.maxOutput = min(req.maxOutput, *limit)
	}

	var messages []any
	if err := json.Unmarshal(fields["messages"], &messages); err != nil || len(messages) == 0 {
		return nil, requestError(`"messages" must be a list with at least one message.`)
	}
	for _, name := range []string{"messages", "tools", "response_format"} {
		var value any
		if json.Unmarshal(fields[name], &value) == nil {
			req.inputGuess += guessTokens(value)
		}
	}
	return req, nil
}

// fileFields hold attachments, whose size in bytes says little about their tokens.
var fileFields = map[string]bool{"url": true, "data": true, "file_data": true}

// guessTokens estimates how many tokens a JSON value takes, rounding up.
func guessTokens(value any) int64 {
	switch v := value.(type) {
	case string:
		return int64(len(v))/bytesPerToken + 1
	case []any:
		var total int64
		for _, item := range v {
			total += guessTokens(item)
		}
		return total
	case map[string]any:
		total := int64(4) // What providers add around each message.
		for name, item := range v {
			if fileFields[name] {
				total += tokensPerFile
			} else {
				total += int64(len(name))/bytesPerToken + guessTokens(item)
			}
		}
		return total
	default:
		return 1
	}
}

// encode builds the body for one provider.
func (r *chatRequest) encode(t *target) ([]byte, error) {
	out := make(map[string]any, len(r.fields)+4)
	for name, value := range r.fields {
		out[name] = value
	}
	out["model"] = t.model
	out[t.provider.OutputLimitField] = r.maxOutput
	if r.stream {
		out["stream"] = true
		out["stream_options"] = map[string]bool{"include_usage": true} // Needed to charge correctly.
	}
	return json.Marshal(out)
}
