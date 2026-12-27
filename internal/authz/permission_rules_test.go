package authz

// 本文件钉住「权限规则**真的可达**」这件事。
//
// 背景：`chmod` / `chown` 的判定原先写在「破坏性工具」循环的 case 分支里，
// 但那个循环开头就是 `desc, ok := dangerousTools[name]; if !ok { continue }`，
// 而 dangerousTools 里**没有**这两个命令名 ⇒ 两个 case **永远进不去**（死代码），
// 于是 `chmod 777 /etc/nginx`、`chown -R root /srv` 全部被判 Safe、**完全不审批**
// （Hermes 在 `tools/approval_detection.py:301-304` 明确拦这两条）。
//
// 「死代码」比「漏规则」更阴险：规则**看起来写了**、测试也照样绿，
// 但它对任何输入都不生效。所以这里除了钉住具体案例，
// 还要钉住**整张表都可达** ——
// 以后再有人把规则写进不可达的分支，这条断言会立刻变红。

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestChmodAndChownAreActuallyClassified 验证 chmod / chown 的判定真的生效。
func TestChmodAndChownAreActuallyClassified(t *testing.T) {
	cases := []struct {
		command string
		want    RiskLevel
		reason  string
	}{
		{"chmod 777 /etc/nginx", RiskDangerous, "chmod 777 必须判危险（Hermes approval_detection.py:301-302 明确拦）"},
		{"chmod -R 777 /srv/app", RiskDangerous, "chmod -R 777 必须判危险"},
		{"chmod 666 /etc/passwd", RiskDangerous, "chmod 666 必须判危险"},
		{"chmod 777 /etc", RiskBlocked, "chmod 777 打在受保护根目录上应当直接硬线拦下"},
		{"chown -R root /srv", RiskDangerous, "chown -R root 必须判危险（Hermes :303-304）"},
		{"chown root /etc/shadow", RiskDangerous, "chown 到 root 必须判危险"},
		{"chmod +x script.sh", RiskNeedsApproval, "普通 chmod 至少要人工确认"},
		{"chown user file.txt", RiskNeedsApproval, "普通 chown 至少要人工确认"},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			got := ClassifyCommand(tc.command)
			assert.Equal(t, tc.want, got.Level, tc.reason)
			assert.NotEmpty(t, got.Reasons, "判定必须给出理由，否则操作员看不懂为什么要批")
		})
	}
}

// TestEveryDangerousToolIsReachable 验证 dangerousTools 表里的每个命令
// **裸调用时都至少要人工确认** —— 也就是「表里写了 ⇒ 规则真的生效」。
//
// 这条断言是为了钉住**死代码**这一类缺陷：
// 如果某条规则的 case 被写在一个 `if !ok { continue }` 之后，
// 它对任何输入都不生效，而整张表看起来是齐的 ✓ —— 只有这条断言能发现。
//
// 例外：三条**参数相关**的命令，裸调用时判定是正确的（不是漏洞）：
//   - dd：必须写设备（of=/dev/...）才算裸磁盘读写；
//   - format：必须带盘符才算格式化系统盘；
//   - diskpart：必须带 clean 才是清空分区。
//
// 这三条在各自的专项用例里覆盖 ✓。
func TestEveryDangerousToolIsReachable(t *testing.T) {
	argumentDependent := map[string]bool{
		"dd":       true,
		"format":   true,
		"diskpart": true,
	}
	for name := range dangerousTools {
		if argumentDependent[name] {
			continue
		}
		t.Run(name, func(t *testing.T) {
			got := ClassifyCommand(name + " target")
			assert.NotEqual(t, RiskSafe, got.Level,
				"dangerousTools 里的 %q 裸调用竟被判 Safe —— 说明它的规则写在了不可达的分支上", name)
			assert.NotEmpty(t, got.Reasons, "%q 的判定必须给出理由", name)
		})
	}
}
