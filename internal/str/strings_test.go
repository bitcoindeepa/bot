package str

import "testing"

func TestMarkdownV2Escape(t *testing.T) {
	tests := []struct{ input, want string }{
		{"", ""},
		{"Hello 世界", "Hello 世界"},
		{`a*b`, `a\*b`},
		{`path\`, `path\\`},
		{`\*\_`, `\\\*\\\_`},
		{`\\`, `\\\\`},
		{"_*[]()~`>#+-=|{}.!", "\\_\\*\\[\\]\\(\\)\\~\\`\\>\\#\\+\\-\\=\\|\\{\\}\\.\\!"},
	}
	for _, tt := range tests {
		if got := MarkdownV2Escape(tt.input); got != tt.want {
			t.Errorf("MarkdownV2Escape(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}
