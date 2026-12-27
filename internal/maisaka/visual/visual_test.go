package visual

import "testing"

func TestLimitLatestImages_KeepsNewest(t *testing.T) {
	msgs := []Message{
		{ItemID: "1", Role: "user", Parts: []Part{{Kind: PartImage, Text: "img1"}}},
		{ItemID: "2", Role: "user", Parts: []Part{{Kind: PartImage, Text: "img2"}}},
		{ItemID: "3", Role: "user", Parts: []Part{{Kind: PartImage, Text: "img3"}}},
	}
	out := LimitLatestImages(msgs, 2, ImageLimitPlaceholder, nil)
	// img1 应被替换为占位
	if out[0].Parts[0].Kind != PartText || out[0].Parts[0].Text != ImageLimitPlaceholder {
		t.Fatalf("最旧的图片应被替换为占位，实际 kind=%s text=%s", out[0].Parts[0].Kind, out[0].Parts[0].Text)
	}
	// img2, img3 应保留
	if out[1].Parts[0].Kind != PartImage || out[2].Parts[0].Kind != PartImage {
		t.Fatal("最新的两张应保留")
	}
}

func TestLimitLatestImages_PreservedItemIDs(t *testing.T) {
	msgs := []Message{
		{ItemID: "keep", Role: "user", Parts: []Part{{Kind: PartImage, Text: "img1"}}},
		{ItemID: "2", Role: "user", Parts: []Part{{Kind: PartImage, Text: "img2"}}},
		{ItemID: "3", Role: "user", Parts: []Part{{Kind: PartImage, Text: "img3"}}},
	}
	preserved := map[string]struct{}{"keep": {}}
	out := LimitLatestImages(msgs, 1, ImageLimitPlaceholder, preserved)
	// preserved 不受限制
	if out[0].Parts[0].Kind != PartImage {
		t.Fatal("preserved 图片应保留")
	}
}

func TestLimitLatestImages_NoImagesUnchanged(t *testing.T) {
	msgs := []Message{
		{ItemID: "1", Role: "user", Parts: []Part{{Kind: PartText, Text: "hello"}}},
	}
	out := LimitLatestImages(msgs, 0, ImageLimitPlaceholder, nil)
	if out[0].Parts[0].Text != "hello" {
		t.Fatal("无图片应不变")
	}
}

func TestResolveEnableVisualPlanner(t *testing.T) {
	provider := func() ModelConfig {
		return ModelConfig{
			Models:      []ModelInfo{{Name: "gpt-4o", Visual: true}},
			PlannerTask: TaskModelConfig{ModelList: []string{"gpt-4o"}},
		}
	}
	if !ResolveEnableVisualPlanner(provider) {
		t.Fatal("全部视觉模型应启用")
	}

	provider2 := func() ModelConfig {
		return ModelConfig{
			Models:      []ModelInfo{{Name: "gpt-4", Visual: false}},
			PlannerTask: TaskModelConfig{ModelList: []string{"gpt-4"}},
		}
	}
	if ResolveEnableVisualPlanner(provider2) {
		t.Fatal("非视觉模型应不启用")
	}
}
