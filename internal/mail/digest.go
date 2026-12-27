package mail

import "strings"

// 邮件的两种格式共用同一份发现、日期和链接。
type Digest struct {
	Intro, Preview, DataNote, Period string
	Findings                         []DigestItem
	Reports                          []DigestLink
	Overview                         DigestLink
}

type DigestItem struct {
	Title, Detail, Extra string
	Link                 DigestLink
}

type DigestLink struct{ Label, URL string }

const digestSettings = "你可以在 Pingoo 的「设置 → 报告」里关闭每日早报。"

const digestTemplate = `{{define "digest-link"}}{{if .URL}}<a href="{{.URL}}" style="` + linkStyle + `">{{.Label}} →</a>{{end}}{{end -}}
{{define "digest"}}<p style="font-size:16px;line-height:1.75">{{.Intro}}</p>
{{range .Findings}}<h3 style="margin:26px 0 8px;font-size:17px">{{.Title}}</h3>
<p style="margin:0 0 10px;line-height:1.8">{{.Detail}}</p>
{{if .Extra}}<p style="margin:0 0 10px;line-height:1.8">{{.Extra}}</p>{{end}}
{{if .Link.URL}}<p style="margin:0;font-weight:600">{{template "digest-link" .Link}}</p>{{end}}{{end}}
{{if .DataNote}}<h3 style="margin:26px 0 8px;font-size:16px">数据提醒</h3><p style="margin:0">{{.DataNote}}</p>{{end}}
{{if .Reports}}<h3>新出的报告</h3>{{range .Reports}}<div>{{template "digest-link" .}}</div>{{end}}{{end}}
{{if .Overview.URL}}<p style="margin-top:24px">{{template "digest-link" .Overview}}</p>{{end}}
<p style="font-size:13px;color:#666;border-top:1px solid #ddd;padding-top:16px">{{.Period}}<br>` + digestSettings + `</p>{{end}}`

func (d Digest) text() string {
	var b strings.Builder
	b.WriteString(d.Intro)
	link := func(l DigestLink) {
		if l.URL != "" {
			b.WriteString("\n" + l.Label + " → " + l.URL)
		}
	}
	for _, item := range d.Findings {
		b.WriteString("\n\n" + item.Title + "\n" + item.Detail)
		if item.Extra != "" {
			b.WriteString("\n\n" + item.Extra)
		}
		link(item.Link)
	}
	if d.DataNote != "" {
		b.WriteString("\n\n数据提醒\n" + d.DataNote)
	}
	if len(d.Reports) > 0 {
		b.WriteString("\n\n新出的报告")
		for _, l := range d.Reports {
			link(l)
		}
	}
	if d.Overview.URL != "" {
		b.WriteString("\n")
		link(d.Overview)
	}
	return b.String() + "\n\n" + d.Period + "\n" + digestSettings
}
