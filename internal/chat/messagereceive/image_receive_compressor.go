package messagereceive

import (
	"crypto/sha256"
	"encoding/hex"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// ImageReceiveProcessReport 统计入站图片处理情况。
//
// 对应 Python：image_receive_compressor.ImageReceiveProcessReport。
type ImageReceiveProcessReport struct {
	CompressedCount int
	DiscardedCount  int
	OriginalBytes   int
	CompressedBytes int
	DiscardedBytes  int
	// RetainedCount 是保留下来的组件数量。
	//
	// Go 的切片是值语义：本函数只能原地改内容、**改不了调用方切片的长度**，
	// 所以被丢弃的组件在尾部被置为 nil，调用方需要用
	// `components[:report.RetainedCount]` 取到真正有效的那一段。
	RetainedCount int
	// DiscardedOversizedNonImageCount 是因超过体积上限而被丢弃的**非图片**组件数量。
	//
	// 以前非图片组件（超大文本、带巨大 base64 的文件、超大语音）一律放行，
	// 体积上限对它们形同虚设；现在它们按同一个字节上限判定，超限即丢弃。
	DiscardedOversizedNonImageCount int
	// DiscardedOversizedNonImageBytes 是上述被丢弃非图片组件的字节数。
	DiscardedOversizedNonImageBytes int
}

// OversizedImageHandleMethod 是过大图片处理方式。
type OversizedImageHandleMethod string

const (
	OversizedCompress OversizedImageHandleMethod = "compress"
	OversizedDiscard  OversizedImageHandleMethod = "discard"
)

// ImageCompressor 压缩图片到指定字节上限。
//
// 对应 Python：utils_image.ImageUtils.compress_image_to_size。
// 实现由调用方注入；返回压缩后的字节。
type ImageCompressor interface {
	Compress(imageBytes []byte, maxBytes int) ([]byte, error)
}

// ProcessReceivedImagesInMessage 按视觉配置处理入站消息中的过大图片组件。
//
// 对应 Python：image_receive_compressor.process_received_images_in_message。
// 本函数原地修改 components：compress 时替换 binary_data 与 binary_hash；
// discard 时从 components 中移除该组件。
func ProcessReceivedImagesInMessage(
	components []datamodel.Component,
	maxSizeBytes int,
	handleMethod OversizedImageHandleMethod,
	compressor ImageCompressor,
) ImageReceiveProcessReport {
	report := ImageReceiveProcessReport{}
	if maxSizeBytes <= 0 {
		return report
	}
	processImageComponents(components, maxSizeBytes, handleMethod, compressor, &report)
	return report
}

func processImageComponents(
	components []datamodel.Component,
	maxBytes int,
	method OversizedImageHandleMethod,
	compressor ImageCompressor,
	report *ImageReceiveProcessReport,
) {
	retained := components[:0]
	for _, component := range components {
		if component == nil {
			continue
		}
		switch c := component.(type) {
		case *datamodel.ImageComponent, *datamodel.EmojiComponent:
			if processImageComponent(c, maxBytes, method, compressor, report) {
				retained = append(retained, component)
			}
		case *datamodel.ForwardNodeComponent:
			if c != nil {
				processImageComponents(c.ForwardComponents, maxBytes, method, compressor, report)
			}
			retained = append(retained, component)
		default:
			// 非图片组件同样受体积上限约束。
			//
			// 以前这里一律放行，于是体积上限只对图片生效：超大文本、
			// 带巨大 base64 的文件、超大语音都能原样进入后续链路。
			// 超限即丢弃，与图片走同一套口径。
			if size := nonImageComponentSize(component); size > maxBytes {
				report.DiscardedCount++
				report.DiscardedBytes += size
				report.DiscardedOversizedNonImageCount++
				report.DiscardedOversizedNonImageBytes += size
				continue
			}
			retained = append(retained, component)
		}
	}
	// 原地写回（Python 使用 components[:] = retained_components）。
	// Go 改不了调用方的切片长度，所以尾部置 nil，
	// 有效长度由 report.RetainedCount 给出。
	for i := range components {
		if i < len(retained) {
			components[i] = retained[i]
		} else {
			components[i] = nil
		}
	}
	report.RetainedCount += len(retained)
}

func processImageComponent(
	component datamodel.Component,
	maxBytes int,
	method OversizedImageHandleMethod,
	compressor ImageCompressor,
	report *ImageReceiveProcessReport,
) bool {
	var binaryData []byte
	var hashField *string
	switch c := component.(type) {
	case *datamodel.ImageComponent:
		binaryData = c.BinaryData
		hashField = &c.BinaryHash
	case *datamodel.EmojiComponent:
		binaryData = c.BinaryData
		hashField = &c.BinaryHash
	default:
		return true
	}

	if len(binaryData) == 0 || len(binaryData) <= maxBytes {
		return true
	}

	if method == OversizedDiscard {
		report.DiscardedCount++
		report.DiscardedBytes += len(binaryData)
		return false
	}

	if method == OversizedCompress {
		// 压缩失败 / 没有压缩器 / 压完还是超限 → **丢弃**。
		//
		// 以前这里是「压缩不了就原样保留」—— 而这张图本来就超过了
		// maxSizeBytes，于是上限被静默绕过：调用方以为限制了体积，
		// 实际超大图片照原样进了后续链路。
		// 「压缩」这个策略的目的就是保证体积上限，压不下来就该丢。
		if compressor == nil {
			report.DiscardedCount++
			report.DiscardedBytes += len(binaryData)
			return false
		}
		compressed, err := compressor.Compress(binaryData, maxBytes)
		if err != nil || len(compressed) == 0 || len(compressed) > maxBytes {
			report.DiscardedCount++
			report.DiscardedBytes += len(binaryData)
			return false
		}
		switch c := component.(type) {
		case *datamodel.ImageComponent:
			c.BinaryData = compressed
		case *datamodel.EmojiComponent:
			c.BinaryData = compressed
		}
		*hashField = sha256Hex(compressed)
		report.CompressedCount++
		report.OriginalBytes += len(binaryData)
		report.CompressedBytes += len(compressed)
		return true
	}

	// 未知策略：按「丢弃」处理，避免超大图片悄悄通过。
	report.DiscardedCount++
	report.DiscardedBytes += len(binaryData)
	return false
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// nonImageComponentSize 估算非图片组件占用的字节数。
//
// 用于体积上限判定：文本按字节数算，文件按 base64 载荷算，
// 语音等二进制组件按二进制长度算，其余按纯文本长度算。
func nonImageComponentSize(component datamodel.Component) int {
	switch c := component.(type) {
	case nil:
		return 0
	case *datamodel.TextComponent:
		return len(c.Text)
	case *datamodel.FileComponent:
		return len(c.Base64Data)
	case *datamodel.VoiceComponent:
		return len(c.BinaryData)
	case *datamodel.LinkComponent:
		return len(c.URL) + len(c.Title)
	case *datamodel.AtComponent:
		size := len(c.TargetUserID)
		if c.TargetUserNickname != nil {
			size += len(*c.TargetUserNickname)
		}
		if c.TargetUserCardname != nil {
			size += len(*c.TargetUserCardname)
		}
		return size
	case *datamodel.ReplyComponent:
		size := len(c.TargetMessageID)
		if c.TargetMessageContent != nil {
			size += len(*c.TargetMessageContent)
		}
		return size
	default:
		return len(component.ToPlainText())
	}
}
