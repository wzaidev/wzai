// 本文件覆盖文本解析管线的编码检测与解析状态落库。
package files

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/db"
)

// TestParseTextEncodings 验证 UTF-8 BOM、UTF-16 与 GB18030 的检测与解码。
func TestParseTextEncodings(t *testing.T) {
	service := newTestService(t, nil)
	cases := []struct {
		name     string
		data     []byte
		want     string
		encoding string
	}{
		{
			name:     "bom.txt",
			data:     append([]byte{0xEF, 0xBB, 0xBF}, []byte("hello")...),
			want:     "hello",
			encoding: "utf-8-sig",
		},
		{
			name:     "utf16.txt",
			data:     []byte{0xFF, 0xFE, 'h', 0x00, 'i', 0x00},
			want:     "hi",
			encoding: "utf-16",
		},
		{
			name:     "gb.txt",
			data:     []byte{0xD6, 0xD0, 0xCE, 0xC4},
			want:     "中文",
			encoding: "gb18030",
		},
	}
	for _, testCase := range cases {
		fileRef, err := service.RegisterBytes(testCase.name, testCase.data, "text/plain")
		require.NoError(t, err)
		text, encoding, err := service.ParseText(fileRef)
		require.NoError(t, err, testCase.name)
		require.Equal(t, testCase.want, text, testCase.name)
		require.Equal(t, testCase.encoding, encoding, testCase.name)

		gdb, err := db.Get()
		require.NoError(t, err)
		var parse db.FileParse
		require.NoError(t, gdb.First(&parse, "file_ref = ?", fileRef).Error)
		require.Equal(t, parserVersion, parse.ParserVersion)
		require.Equal(t, "ready", parse.State)
		require.Equal(t, testCase.encoding, parse.Encoding)
	}
}

// TestParseTextRejectsUnsupportedExtension 验证仅允许文档类扩展名。
func TestParseTextRejectsUnsupportedExtension(t *testing.T) {
	service := newTestService(t, nil)
	fileRef, err := service.RegisterBytes("data.bin", []byte("hello"), "application/octet-stream")
	require.NoError(t, err)
	_, _, err = service.ParseText(fileRef)
	require.Error(t, err)
}

// TestDetectEncoding 验证编码检测的纯函数行为。
func TestDetectEncoding(t *testing.T) {
	require.Equal(t, "utf-8", DetectEncoding([]byte("plain")))
	require.Equal(t, "utf-8-sig", DetectEncoding([]byte{0xEF, 0xBB, 0xBF, 'a'}))
	require.Equal(t, "utf-16", DetectEncoding([]byte{0xFF, 0xFE, 'a', 0x00}))
	require.Equal(t, "gb18030", DetectEncoding([]byte{0xD6, 0xD0}))
}
