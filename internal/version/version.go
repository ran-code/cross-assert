// Package version 提供工具版本号：源码默认 dev，发布构建时用 -ldflags 注入实际 tag。
package version

// Version 工具版本号。
// 本地 go build 不注入 → "dev"；发布构建传
// -ldflags "-X github.com/ran-code/cross-assert/internal/version.Version=v0.1.0"。
var Version = "dev"
