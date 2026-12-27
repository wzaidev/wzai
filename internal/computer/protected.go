// 本文件把沙盒的「受保护路径」检查接到共享实现上。
//
// 清单与匹配逻辑在 internal/safepaths —— authz 侧的命令重定向检查也用同一份规则 ✓
// （internal/authz 不能 import internal/computer，反过来可以 ✓）。
//
// 本文件只负责：取配置 → 调匹配 → 把结果翻译成错误 ✓。
package computer

import (
	"fmt"

	"github.com/maibot/maibot/internal/safepaths"
)

// checkProtectedPath 校验写入目标是否命中受保护路径清单。
//
// 与「先读再写」是**两条独立的规则**：这里报的是“受保护路径”，
// 那边的理由是“未读取过”，互不覆盖。
func (s *Service) checkProtectedPath(full string) error {
	s.mu.Lock()
	extra := append([]string(nil), s.ProtectedPaths...)
	removed := append([]string(nil), s.UnprotectedPaths...)
	s.mu.Unlock()

	if pattern := safepaths.Match(full, extra, removed); pattern != "" {
		return fmt.Errorf("拒绝写入受保护路径（%s）：该路径在凭据/系统关键文件清单里，"+
			"如确需写入请先调整 computer.protected_paths 配置", pattern)
	}
	return nil
}
