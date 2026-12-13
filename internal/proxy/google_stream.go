package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

const googleStreamMaxBytes = 64 << 20

func googleChunks(body io.Reader, stream bool, subscription bool) func() ([]byte, error) {
	if !stream {
		var once bool
		return func() ([]byte, error) {
			if once {
				return nil, io.EOF
			}
			once = true
			raw, err := io.ReadAll(io.LimitReader(body, googleStreamMaxBytes+1))
			if err != nil {
				return nil, err
			}
			if len(raw) > googleStreamMaxBytes {
				return nil, errors.New("Gemini response exceeds the size limit")
			}
			return googleUnwrapChunk(raw, subscription)
		}
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), googleStreamMaxBytes)
	var total int
	var data bytes.Buffer
	var event string
	readFrame := func() ([]byte, error) {
		for scanner.Scan() {
			line := scanner.Text()
			total += len(line) + 1
			if total > googleStreamMaxBytes {
				return nil, errors.New("Gemini stream exceeds the size limit")
			}
			if line == "" {
				if data.Len() == 0 {
					event = ""
					continue
				}
				payload := bytes.TrimSuffix(data.Bytes(), []byte("\n"))
				frameEvent := event
				data.Reset()
				event = ""
				if frameEvent == "error" {
					return nil, errors.New("Gemini stream returned an error event")
				}
				return googleUnwrapChunk(payload, subscription)
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "data":
				if data.Len()+len(value)+1 > googleStreamMaxBytes {
					return nil, errors.New("Gemini stream frame exceeds the size limit")
				}
				data.WriteString(value)
				data.WriteByte('\n')
			case "event":
				event = value
			}
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
		if data.Len() != 0 {
			return nil, errors.New("truncated Gemini stream event")
		}
		return nil, io.EOF
	}
	return readFrame
}

func googleUnwrapChunk(raw []byte, subscription bool) ([]byte, error) {
	var value json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil || len(value) == 0 || string(value) == "null" {
		return nil, errors.New("invalid Gemini response JSON")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(value, &object); err != nil || object == nil {
		return nil, errors.New("Gemini response must be a JSON object")
	}
	if _, ok := object["error"]; ok {
		return nil, errors.New("Gemini returned an error response")
	}
	if subscription {
		if wrapped, ok := object["response"]; ok {
			if len(wrapped) == 0 || string(wrapped) == "null" {
				return nil, errors.New("invalid AGY Gemini response envelope")
			}
			var response map[string]json.RawMessage
			if json.Unmarshal(wrapped, &response) != nil || response == nil {
				return nil, errors.New("invalid AGY Gemini response envelope")
			}
			if _, ok := response["error"]; ok {
				return nil, errors.New("Gemini returned an error response")
			}
			return append([]byte(nil), wrapped...), nil
		}
	}
	return append([]byte(nil), value...), nil
}

func googleNativeReply(w http.ResponseWriter, model string, stream bool, next func() ([]byte, error)) error {
	if !stream {
		chunk, err := next()
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json")
		_, err = w.Write(chunk)
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	complete := false
	for {
		chunk, err := next()
		if errors.Is(err, io.EOF) {
			if !complete {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
		var event struct {
			Candidates     []struct{ FinishReason string }
			PromptFeedback struct{ BlockReason string }
		}
		if err := json.Unmarshal(chunk, &event); err != nil {
			return err
		}
		if event.PromptFeedback.BlockReason != "" || len(event.Candidates) > 0 && event.Candidates[0].FinishReason != "" {
			complete = true
		}
		frame := append(append([]byte("data: "), chunk...), []byte("\n\n")...)
		if _, err := w.Write(frame); err != nil {
			return err
		}
		if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
	}
}
