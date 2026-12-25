package adapters

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
)

// documentBody frames data as a sendDocument form without copying it: only
// the form fields and part headers before it and the closing boundary after it
// are built in memory.
func documentBody(chatID, filename string, data []byte) (io.Reader, string, int64, error) {
	var frame bytes.Buffer
	w := multipart.NewWriter(&frame)
	if err := w.WriteField("chat_id", chatID); err != nil {
		return nil, "", 0, fmt.Errorf("write chat_id: %w", err)
	}
	if err := w.WriteField("disable_notification", "true"); err != nil {
		return nil, "", 0, fmt.Errorf("write disable_notification: %w", err)
	}
	if _, err := w.CreateFormFile("document", filename); err != nil {
		return nil, "", 0, fmt.Errorf("create form file: %w", err)
	}
	head := frame.Len()
	if err := w.Close(); err != nil {
		return nil, "", 0, fmt.Errorf("close multipart: %w", err)
	}
	framing := frame.Bytes()
	body := io.MultiReader(bytes.NewReader(framing[:head]), bytes.NewReader(data), bytes.NewReader(framing[head:]))
	return body, w.FormDataContentType(), int64(len(framing) + len(data)), nil
}
