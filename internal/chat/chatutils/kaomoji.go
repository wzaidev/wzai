package chatutils

import (
	"regexp"
	"strconv"
	"strings"
)

// kaomojiPattern 对应 Python utils.protect_kaomoji 中的正则。
//
// 两种形态：
//  1. 括号包裹、内部至少包含一个非中文/英文/数字/空白的字符；
//  2. 连续 2-15 个颜文字常用符号（无括号形态）。
var kaomojiPattern = regexp.MustCompile(
	`([(\[（【][^()\[\]（）【】]*?[^一-龥a-zA-Z0-9\s][^()\[\]（）【】]*?[)\]）】])` +
		`|` +
		`([▼▽・ᴥω･﹏^><≧≦￣｀´∀ヮДд︿﹀へ｡ﾟ╥╯╰︶︹•⁄]{2,15})`,
)

// ProtectKaomoji 识别并保护句子中的颜文字，替换为占位符。
//
// 对应 Python：utils.protect_kaomoji。
// 返回处理后的句子以及 占位符 -> 颜文字 的映射。
func ProtectKaomoji(sentence string) (string, map[string]string) {
	matches := kaomojiPattern.FindAllStringSubmatch(sentence, -1)
	placeholderToKaomoji := make(map[string]string, len(matches))

	for _, match := range matches {
		kaomoji := ""
		if len(match) > 1 && match[1] != "" {
			kaomoji = match[1]
		} else if len(match) > 2 {
			kaomoji = match[2]
		}
		if kaomoji == "" {
			continue
		}
		// 表情包占位符不当作颜文字保护。
		if strings.HasPrefix(kaomoji, "[表情包") && strings.HasSuffix(kaomoji, "]") {
			continue
		}
		placeholder := "__KAOMOJI_" + strconv.Itoa(len(placeholderToKaomoji)) + "__"
		sentence = strings.Replace(sentence, kaomoji, placeholder, 1)
		placeholderToKaomoji[placeholder] = kaomoji
	}
	return sentence, placeholderToKaomoji
}

// RecoverKaomoji 根据映射表恢复句子中的颜文字。
//
// 对应 Python：utils.recover_kaomoji。
func RecoverKaomoji(sentences []string, placeholderToKaomoji map[string]string) []string {
	recovered := make([]string, 0, len(sentences))
	for _, sentence := range sentences {
		for placeholder, kaomoji := range placeholderToKaomoji {
			sentence = strings.ReplaceAll(sentence, placeholder, kaomoji)
		}
		recovered = append(recovered, sentence)
	}
	return recovered
}
