package report

import (
	"html/template"
	"os"
	"time"
)

var htmlTmpl = template.Must(template.New("r").Funcs(template.FuncMap{
	"ms": func(d time.Duration) int64 { return d.Milliseconds() },
}).Parse(`<!doctype html><meta charset="utf-8"><title>Test report</title>
<style>body{font:14px system-ui;margin:2rem}.passed{color:#0a7d33}.failed{color:#c62828}.skipped{color:#888}
table{border-collapse:collapse;margin:.3rem 0 1rem 1rem}td,th{border:1px solid #ddd;padding:2px 8px;text-align:left}pre{margin:0;white-space:pre-wrap}</style>
<h1>Test report</h1>
<p>{{.S.Total}} cases: <b class=passed>{{.S.Passed}} passed</b>, <b class=failed>{{.S.Failed}} failed</b>, <b class=skipped>{{.S.Skipped}} skipped</b></p>
{{range .R}}<h3 class="{{.Status}}">{{.Status}} — {{.Name}} <small>({{ms .Duration}} ms, {{.File}})</small></h3>
{{if .Reason}}<p>{{.Reason}}</p>{{end}}
<table><tr><th>phase</th><th>step</th><th>status</th><th>attempts</th><th>ms</th><th>error</th></tr>
{{range .Steps}}<tr><td>{{.Phase}}</td><td>{{.Name}}</td><td class="{{.Status}}">{{.Status}}</td><td>{{.Attempts}}</td><td>{{ms .Duration}}</td><td><pre>{{.Error}}</pre></td></tr>{{end}}</table>
{{end}}`))

// WriteHTML writes a self-contained HTML report.
func WriteHTML(path string, rs []*CaseReport) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return htmlTmpl.Execute(f, map[string]any{"R": rs, "S": Summarize(rs)})
}
