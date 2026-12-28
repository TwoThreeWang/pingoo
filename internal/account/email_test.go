package account

import "testing"

func TestIsGmail(t *testing.T) {
	for _, email := range []string{"a@gmail.com", " A.B+tag-1@GMAIL.COM ", "a+tag+test@gmail.com"} {
		if !IsGmail(email) {
			t.Errorf("应接受 %q", email)
		}
	}
	for _, email := range []string{
		"", "@gmail.com", "a@fakegmail.com", "a@googlemail.com", "a@other.com", "a@gmail.com.example",
		"a@sub.gmail.com", "a@other.com@gmail.com", "a..b@gmail.com", "a b@gmail.com",
		"Name <a@gmail.com>", "a@gmail.com\r\nBcc: other@gmail.com",
	} {
		if IsGmail(email) {
			t.Errorf("应拒绝 %q", email)
		}
	}
}
