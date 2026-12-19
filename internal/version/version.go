// Package version 提供工具版本号。三种来源，优先级从高到低：
//  1. 发布包构建：release.sh 用 -ldflags 注入实际 tag（最高优先，发布二进制永远准）
//  2. go install module@vX.Y.Z：用户侧编译无法注入 ldflags，但 Go 会把模块版本
//     写进构建信息（debug.ReadBuildInfo().Main.Version），这里自动读取兜底。
//     判据：go install 从模块代理下载、没有 VCS 信息；本地源码构建一定带 vcs.revision
//  3. 本地源码构建（go build / go run）：保持 "dev"，与文档承诺一致
package version

import "runtime/debug"

// Version 工具版本号。
// 本地 go build 不注入 → "dev"；发布构建传
// -ldflags "-X github.com/ran-code/cross-assert/internal/version.Version=v0.1.0"。
var Version = "dev"

func init() {
	if Version != "dev" {
		return // 已由 ldflags 注入，不再覆盖
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return // 本地源码构建：带 VCS 戳，保持 dev
		}
	}
	// go install module@vX.Y.Z：无 VCS 信息，Main.Version 即用户请求的版本
	if v := info.Main.Version; v != "" && v != "(devel)" {
		Version = v
	}
}
