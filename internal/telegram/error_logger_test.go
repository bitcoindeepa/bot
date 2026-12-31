package telegram

import (
	"errors"
	"strings"
	"testing"
)

func TestErrorLoggerEscapesMarkdownV2(t *testing.T) {
	logger := &ErrorLogger{}
	msg := logger.formatErrorMessage(errors.New(`missing files\*.txt`), "read")
	if want := `> missing files\\\*\.txt`; !strings.Contains(msg, want) {
		t.Errorf("error message %q does not contain %q", msg, want)
	}
}
