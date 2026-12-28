// Package account 定义 Pingoo 账号的邮箱规则。
package account

import (
	"errors"
	"net/mail"
	"strings"
)

var ErrGmailOnly = errors.New("请使用 Gmail 邮箱（@gmail.com）")

func Normalize(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// ValidAddress 只接受纯地址，拒绝显示名和额外的邮件头。
func ValidAddress(email string) bool {
	if len(email) > 254 || strings.ContainsAny(email, " \t\r\n<>\"") {
		return false
	}
	a, err := mail.ParseAddress(email)
	return err == nil && a.Address == email
}

func IsGmail(email string) bool {
	email = Normalize(email)
	return strings.HasSuffix(email, "@gmail.com") && ValidAddress(email)
}
