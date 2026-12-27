// Package runtime 版本比较器。
//
// 对应 Python 版 runner/manifest_validator.py 的 VersionComparator。
package runtime

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// semverPattern 是严格三段式语义版本号。
var semverPattern = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// snapshotPattern 匹配 -snapshot.N 后缀。
var snapshotPattern = regexp.MustCompile(`-snapshot\.\d+`)

// digitsPattern 匹配纯数字点分形式。
var digitsPattern = regexp.MustCompile(`^\d+(\.\d+){0,2}$`)

// NormalizeVersion 把版本号规范化为三段式 major.minor.patch。
// 输入为空或非法时返回 0.0.0。
func NormalizeVersion(version string) string {
	if version == "" {
		return "0.0.0"
	}
	normalized := strings.TrimSpace(version)
	normalized = snapshotPattern.ReplaceAllString(normalized, "")
	parts := strings.Split(normalized, ".")
	// 去掉预发布/构建后缀（对应 Python packaging.Version 的 release 部分）。
	for i, p := range parts {
		if idx := strings.IndexAny(p, "-+"); idx >= 0 {
			p = p[:idx]
		}
		if _, err := strconv.Atoi(p); err != nil {
			p = digitsOnly(p)
		}
		parts[i] = p
	}
	if len(parts) >= 3 && allDigits(parts[:3]) {
		return strings.Join(parts[:3], ".")
	}
	if digitsPattern.MatchString(normalized) {
		out := append([]string{}, strings.Split(normalized, ".")...)
		for len(out) < 3 {
			out = append(out, "0")
		}
		return strings.Join(out[:3], ".")
	}
	return "0.0.0"
}

func digitsOnly(s string) string {
	out := strings.Builder{}
	for _, r := range s {
		if r >= '0' && r <= '9' {
			out.WriteRune(r)
		}
	}
	if out.Len() == 0 {
		return "0"
	}
	return out.String()
}

func allDigits(parts []string) bool {
	for _, p := range parts {
		if _, err := strconv.Atoi(p); err != nil {
			return false
		}
	}
	return true
}

// ParseVersion 把版本字符串解析为可比较的整数三元组；失败时返回 (0,0,0)。
func ParseVersion(version string) (int, int, int) {
	normalized := NormalizeVersion(version)
	parts := strings.Split(normalized, ".")
	if len(parts) != 3 {
		return 0, 0, 0
	}
	nums := make([]int, 3)
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			return 0, 0, 0
		}
		nums[i] = v
	}
	return nums[0], nums[1], nums[2]
}

// CompareVersions 比较两个版本号：-1 / 0 / 1。
func CompareVersions(v1, v2 string) int {
	a1, b1, c1 := ParseVersion(v1)
	a2, b2, c2 := ParseVersion(v2)
	if a1 != a2 {
		if a1 < a2 {
			return -1
		}
		return 1
	}
	if b1 != b2 {
		if b1 < b2 {
			return -1
		}
		return 1
	}
	if c1 != c2 {
		if c1 < c2 {
			return -1
		}
		return 1
	}
	return 0
}

// VersionInRange 判断版本是否落在 [min,max] 闭区间内；区间为空表示不限制。
// 返回 (是否满足, 失败原因)。
func VersionInRange(version, minVersion, maxVersion string) (bool, string) {
	if minVersion == "" && maxVersion == "" {
		return true, ""
	}
	normalized := NormalizeVersion(version)
	if minVersion != "" {
		normalizedMin := NormalizeVersion(minVersion)
		if CompareVersions(normalized, normalizedMin) < 0 {
			return false, fmt.Sprintf("版本 %s 低于最小要求 %s", normalized, normalizedMin)
		}
	}
	if maxVersion != "" {
		normalizedMax := NormalizeVersion(maxVersion)
		if CompareVersions(normalized, normalizedMax) > 0 {
			return false, fmt.Sprintf("版本 %s 高于最大支持 %s", normalized, normalizedMax)
		}
	}
	return true, ""
}

// IsSameMajorMinorHigherVersion 判断版本是否仅因修订号更高而超过声明上限。
func IsSameMajorMinorHigherVersion(version, maxVersion string) bool {
	if version == "" || maxVersion == "" {
		return false
	}
	cMaj, cMin, _ := ParseVersion(version)
	mMaj, mMin, _ := ParseVersion(maxVersion)
	return cMaj == mMaj && cMin == mMin && CompareVersions(version, maxVersion) > 0
}

// IsValidSemver 判断字符串是否为严格三段式语义版本号 X.Y.Z。
func IsValidSemver(version string) bool {
	return semverPattern.MatchString(strings.TrimSpace(version))
}
