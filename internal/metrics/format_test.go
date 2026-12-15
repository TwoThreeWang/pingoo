package metrics

import "testing"

func TestBookTitle(t *testing.T) {
	cases := [][3]string{
		{"随机小姐姐", "/a", "《随机小姐姐》"},
		{"《谷雨》(S01E01) - 在线播放", "/w", "《谷雨》(S01E01) - 在线播放"},
		{"", "/search", "/search"},
		{"(not set)", "/x", "/x"},
	}
	for _, c := range cases {
		if got := BookTitle(c[0], c[1]); got != c[2] {
			t.Errorf("BookTitle(%q) = %q, want %q", c[0], got, c[2])
		}
	}
	if got := Thousands(1234567); got != "1,234,567" {
		t.Errorf("Thousands = %q", got)
	}
}

func TestSourceLabel(t *testing.T) {
	cases := [][3]string{
		{"Organic Search", "yandex.tm", "Yandex 搜索"},
		{"Organic Search", "tv.yandex.com", "Yandex 搜索"},
		{"Organic Search", "google", "Google 搜索"},
		{"Direct", "(direct)", "直接访问"},
		{"Referral", "(other)", "其他（GA 合并的小来源）"},
	}
	for _, c := range cases {
		if got := SourceLabel(c[0], c[1]); got != c[2] {
			t.Errorf("SourceLabel(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestSearchOpportunitySplit(t *testing.T) {
	rows := []QueryRow{
		{Query: "near", Pos: 10, Impr: 1000, Clicks: 15, CTR: 0.015, Expected: ExpectedCTR(10)},
		{Query: "lowctr", Pos: 3, Impr: 1000, Clicks: 10, CTR: 0.010, Expected: ExpectedCTR(3)},
		{Query: "healthy", Pos: 2, Impr: 1000, Clicks: 200, CTR: 0.20, Expected: ExpectedCTR(2)},
	}
	near := nearQueries(rows, 28)
	ctr := ctrQueries(rows, 28)
	if len(near) != 1 || near[0].Query != "near" {
		t.Fatalf("nearQueries = %+v", near)
	}
	if len(ctr) != 1 || ctr[0].Query != "lowctr" {
		t.Fatalf("ctrQueries = %+v", ctr)
	}
}
