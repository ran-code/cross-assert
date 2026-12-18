package report

import (
	"strings"
	"testing"

	"github.com/ran-code/cross-assert/internal/config"
)

func TestSetEnvMasksPasswordKeepsConnectionInfo(t *testing.T) {
	cfg := &config.Config{
		TargetBaseURL: "http://127.0.0.1:8080",
		ListenAddr:    []string{"18080"},
		LogPath:       "../log/svc.log",
		Store: []config.Store{
			{
				ID: "db", Type: "mysql",
				Config: map[string]any{
					"host": "db.internal", "port": 3306, "database": "pay_demo",
					"user": "root", "password": "super-secret",
				},
			},
			{ID: "cache", Type: "redis", Config: map[string]any{"host": "127.0.0.1", "port": 6379}},
			{ID: "unused", Type: "mysql", Config: map[string]any{"password": "not-shown"}},
		},
	}
	r := NewRun("pay-service")
	r.SetEnv(cfg, []string{"db", "cache"})

	md := RenderMarkdown(r)
	if strings.Contains(md, "super-secret") || strings.Contains(md, "not-shown") {
		t.Errorf("报告泄露了密码：\n%s", md)
	}
	if !strings.Contains(md, "***") {
		t.Errorf("报告未显示打码占位：\n%s", md)
	}
	if !strings.Contains(md, "db.internal") || !strings.Contains(md, "pay_demo") {
		t.Errorf("连接信息应保留以便还原现场：\n%s", md)
	}
	if len(r.Env.Store) != 2 {
		t.Errorf("只应记录本次用到的 2 个 store，实际 %d", len(r.Env.Store))
	}
	// 原配置不能被打码改动（报告复制了一份）
	if cfg.Store[0].Config["password"] != "super-secret" {
		t.Errorf("SetEnv 改动了原配置：%v", cfg.Store[0].Config["password"])
	}
}
