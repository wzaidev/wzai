// 版本比较与「强制插件兼容」开关的单元测试。
//
// 对应 Python 版 runner/manifest_validator.py 的 VersionComparator
// 与 compat_policy.py 的取值编码。
package runtime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestVersionHelpers 验证版本号规范化、比较与区间判断。
func TestVersionHelpers(t *testing.T) {
	// 规范化：去掉 snapshot 后缀、补齐三段式、非法输入归零。
	require.Equal(t, "1.2.3", NormalizeVersion("1.2.3-snapshot.4"))
	require.Equal(t, "1.2.0", NormalizeVersion("1.2"))
	require.Equal(t, "1.2.3", NormalizeVersion(" 1.2.3 "))
	require.Equal(t, "0.0.0", NormalizeVersion(""))
	require.Equal(t, "0.0.0", NormalizeVersion("not-a-version"))

	// 严格三段式校验。
	require.True(t, IsValidSemver("1.2.3"))
	require.False(t, IsValidSemver("1.2"))
	require.False(t, IsValidSemver("1.2.3-beta"))

	// 比较：数值而非字典序。
	require.Equal(t, -1, CompareVersions("1.2.3", "1.10.0"))
	require.Equal(t, 0, CompareVersions("1.2.3", "1.2.3"))
	require.Equal(t, 1, CompareVersions("2.0.0", "1.9.9"))

	// 区间判断（闭区间；空区间不限制）。
	ok, _ := VersionInRange("1.5.0", "1.0.0", "2.0.0")
	require.True(t, ok)
	ok, _ = VersionInRange("0.9.0", "1.0.0", "2.0.0")
	require.False(t, ok)
	ok, _ = VersionInRange("2.0.1", "1.0.0", "2.0.0")
	require.False(t, ok)
	ok, _ = VersionInRange("9.9.9", "", "")
	require.True(t, ok)

	// 同主次版本、补丁号更高。
	require.True(t, IsSameMajorMinorHigherVersion("1.2.4", "1.2.3"))
	require.False(t, IsSameMajorMinorHigherVersion("1.3.0", "1.2.3"))
	require.False(t, IsSameMajorMinorHigherVersion("", "1.2.3"))
}

// TestCompatPolicyEnvRoundTrip 验证「强制插件兼容」开关的环境变量编码与解析。
func TestCompatPolicyEnvRoundTrip(t *testing.T) {
	require.Equal(t, "1", BuildForcePluginCompatibilityEnv(true))
	require.Equal(t, "0", BuildForcePluginCompatibilityEnv(false))

	for _, raw := range []string{"1", "true", " TRUE ", "yes", "on"} {
		require.True(t, ParseForcePluginCompatibilityEnv(raw), "取值 %q 应解析为开启", raw)
	}
	for _, raw := range []string{"0", "false", "no", "off", ""} {
		require.False(t, ParseForcePluginCompatibilityEnv(raw), "取值 %q 应解析为关闭", raw)
	}
}
