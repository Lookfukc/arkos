package config

import "testing"

// 只在 ci-red-check 这个分支上存在：故意失败，用来看 CI 会不会变红。
func TestThisOneFailsOnPurpose(t *testing.T) {
	t.Fatal("故意失败：确认 CI 会变红")
}
