package mail

import (
	"fmt"
	"strings"
)

// 邮件的两种格式共用同一份发现、数字、日期和链接。
type Digest struct {
	Intro           string
	Findings        []DigestItem
	Sites           []DigestRow
	Alerts, Reports []DigestLink
}

type DigestItem struct {
	Title, Detail string
	Links         []DigestLink
}

type DigestLink struct{ Label, URL string }

type DigestRow struct{ Name, Date, Visitors, Delta, Views, Search string }

const digestNote = "访客增减与上周同一天相比。— 表示没有对应日期的记录；0 表示已有记录，数值为零。Google 搜索数据可能补记。"
const digestSettings = "可在「设置 → 报告」关闭每日邮件简报。"

const digestTemplate = `{{define "digest-link"}}{{if .URL}}<a href="{{.URL}}" style="` + linkStyle + `">{{.Label}}</a>{{else}}{{.Label}}{{end}}{{end -}}
{{define "digest"}}<p>{{.Intro}}</p>
{{range .Findings}}<h3>{{.Title}}</h3><p style="white-space:pre-line">{{.Detail}}</p>{{range .Links}}<div>{{template "digest-link" .}}</div>{{end}}{{end}}
{{if .Alerts}}<h3>需要关注</h3>{{range .Alerts}}<div>{{template "digest-link" .}}</div>{{end}}{{end}}
<h3>各站一览</h3><table cellpadding="4" cellspacing="0" style="border-collapse:collapse;width:100%;font-size:14px;text-align:right">
<thead><tr><th align="left">网站</th><th>访客</th><th>比上周</th><th>浏览量</th><th>搜索点击</th></tr></thead>
<tbody>{{range .Sites}}<tr><th align="left" scope="row" style="overflow-wrap:anywhere">{{.Name}}{{if .Date}}<br><small>{{.Date}}</small>{{end}}</th><td>{{.Visitors}}</td><td>{{.Delta}}</td><td>{{.Views}}</td><td>{{.Search}}</td></tr>{{end}}</tbody></table>
<p><small>` + digestNote + `</small></p>{{if .Reports}}<h3>新出的报告</h3>{{range .Reports}}<div>{{template "digest-link" .}}</div>{{end}}{{end}}
<p><small>` + digestSettings + `</small></p>{{end}}`

func (d Digest) text() string {
	var b strings.Builder
	b.WriteString(d.Intro)
	link := func(l DigestLink) {
		b.WriteString("\n" + l.Label)
		if l.URL != "" {
			b.WriteString(" " + l.URL)
		}
	}
	for _, item := range d.Findings {
		fmt.Fprintf(&b, "\n\n%s\n%s", item.Title, item.Detail)
		for _, l := range item.Links {
			link(l)
		}
	}
	if len(d.Alerts) > 0 {
		b.WriteString("\n\n需要关注")
		for _, l := range d.Alerts {
			link(l)
		}
	}
	b.WriteString("\n\n各站一览")
	for _, row := range d.Sites {
		fmt.Fprintf(&b, "\n%s%s · 访客 %s（比上周 %s）· 浏览量 %s · 搜索点击 %s", row.Name, row.Date, row.Visitors, row.Delta, row.Views, row.Search)
	}
	b.WriteString("\n" + digestNote)
	if len(d.Reports) > 0 {
		b.WriteString("\n\n新出的报告")
		for _, l := range d.Reports {
			link(l)
		}
	}
	return b.String() + "\n\n" + digestSettings
}
