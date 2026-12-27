package person

import "testing"

// TestGetPersonID 覆盖人物 ID 生成。
func TestGetPersonID(t *testing.T) {
	id1 := GetPersonID("qq", "123456")
	id2 := GetPersonID("qq", "123456")
	if id1 != id2 {
		t.Error("相同输入应生成相同 ID")
	}
	id3 := GetPersonID("qq", "789")
	if id1 == id3 {
		t.Error("不同用户应有不同 ID")
	}
	id4 := GetPersonID("adapter-qq", "123456")
	if id4 != id1 {
		t.Errorf("platform-xxx 前缀应被剥离: %s != %s", id4, id1)
	}
}

// TestLevenshteinDistance 覆盖编辑距离。
func TestLevenshteinDistance(t *testing.T) {
	tests := []struct {
		s1, s2 string
		want   int
	}{
		{"abc", "abc", 0},
		{"abc", "abd", 1},
		{"abc", "", 3},
		{"", "abc", 3},
		{"kitten", "sitting", 3},
		{"中文", "中问", 1},
	}
	for _, tt := range tests {
		got := LevenshteinDistance(tt.s1, tt.s2)
		if got != tt.want {
			t.Errorf("LevenshteinDistance(%q, %q) = %d, want %d", tt.s1, tt.s2, got, tt.want)
		}
	}
}

// TestCalculateStringSimilarity 覆盖相似度计算。
func TestCalculateStringSimilarity(t *testing.T) {
	tests := []struct {
		s1, s2 string
		want   float64
	}{
		{"abc", "abc", 1.0},
		{"abc", "", 0.0},
		{"abc", "abd", 2.0 / 3.0},
	}
	for _, tt := range tests {
		got := CalculateStringSimilarity(tt.s1, tt.s2)
		if abs(got-tt.want) > 1e-9 {
			t.Errorf("CalculateStringSimilarity(%q, %q) = %v, want %v", tt.s1, tt.s2, got, tt.want)
		}
	}
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}
