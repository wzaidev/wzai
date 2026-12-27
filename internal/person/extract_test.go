package person

// 人物记忆点抽取的去重与空输入处理测试（extract.go）。
//
// 两个不变量：
//  1. 同一条消息里把同一件事说两遍，档案里只能有一条记忆点；
//  2. 空 / 纯空白 / 纯标点的输入不产生任何记忆点，也不报错、不 panic。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtractedFactsAreDeduplicated 验证重复事实不会被重复记录。
//
// 表驱动覆盖重复形态：
//   - 完全相同的事实说两遍；
//   - 同一件事但空白不同（"喜欢  咖啡" vs "喜欢 咖啡"）——
//     规范化后（内部空白折叠）视为同一件事，只保留一条；
//   - 同一件事但表述不同（"喜欢喝咖啡" vs "爱喝咖啡"）——
//     字面不同属于不同表述，各自保留。
func TestExtractedFactsAreDeduplicated(t *testing.T) {
	cases := []struct {
		name      string
		text      string
		want      []string
		wantCount int
	}{
		{
			name:      "同一件事说两遍",
			text:      "用户喜欢喝咖啡。用户喜欢喝咖啡。",
			want:      []string{"用户喜欢喝咖啡"},
			wantCount: 1,
		},
		{
			name:      "同一件事在三句话里重复",
			text:      "他住在上海。他住在上海。他住在上海。",
			want:      []string{"他住在上海"},
			wantCount: 1,
		},
		{
			name:      "重复事实夹杂其它事实",
			text:      "用户喜欢喝咖啡。用户是夜猫子。用户喜欢喝咖啡。",
			want:      []string{"用户喜欢喝咖啡", "用户是夜猫子"},
			wantCount: 2,
		},
		{
			name:      "重复事实的空白不同也算一条",
			text:      "用户喜欢  咖啡。用户喜欢 咖啡。",
			want:      []string{"用户喜欢 咖啡"},
			wantCount: 1,
		},
		{
			name:      "同一件事不同表述算两条",
			text:      "用户喜欢喝咖啡。用户爱喝咖啡。",
			want:      []string{"用户喜欢喝咖啡", "用户爱喝咖啡"},
			wantCount: 2,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// 抽取阶段：重复事实只出现一次。
			got := ExtractMemoryPoints(tc.text)
			assert.Len(t, got, tc.wantCount, "抽取出的事实条数不符：%s", tc.name)
			assert.Equal(t, tc.want, got, "抽取出的事实内容不符：%s", tc.name)

			// 写入阶段：同一段文本抽取出的事实合并进档案后，条数不变。
			p := &Person{PersonID: "pid-dedup", MemoryPoints: []string{}}
			added := p.AddMemoryPointsFromText(tc.text)
			assert.Len(t, added, tc.wantCount, "新增的记忆点条数不符：%s", tc.name)
			assert.Len(t, p.MemoryPoints, tc.wantCount, "档案里的记忆点条数不符：%s", tc.name)
			assert.Equal(t, tc.want, p.MemoryPoints, "档案里的记忆点内容不符：%s", tc.name)
		})
	}
}

// TestExtractionIgnoresEmptyOrWhitespaceInput 验证空输入不产生事实。
//
// 表驱动覆盖：空串、纯空白、制表符/换行、纯标点、纯符号。
// 断言：不报错、不 panic、抽不出任何事实、档案保持为空。
func TestExtractionIgnoresEmptyOrWhitespaceInput(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"空字符串", ""},
		{"单个空格", " "},
		{"纯空白", "   \t  "},
		{"换行与回车", "\n\r\n"},
		{"中文标点", "。。。！！？；"},
		{"英文标点", "..."},
		{"纯符号", "!!!???---***"},
		{"标点与空白混合", "  。 ， ！ \t "},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// 抽取阶段：不报错、不 panic、没有结果。
			var got []string
			require.NotPanics(t, func() {
				got = ExtractMemoryPoints(tc.text)
			}, "抽取不应 panic：%s", tc.name)
			assert.Empty(t, got, "空输入不应抽出事实：%s", tc.name)

			// 写入阶段：同样不产生任何记忆点。
			p := &Person{PersonID: "pid-empty", MemoryPoints: []string{}}
			var added []string
			require.NotPanics(t, func() {
				added = p.AddMemoryPointsFromText(tc.text)
			}, "写入不应 panic：%s", tc.name)
			assert.Empty(t, added, "空输入不应新增记忆点：%s", tc.name)
			assert.Empty(t, p.MemoryPoints, "档案不应出现空记忆点：%s", tc.name)
		})
	}
}
