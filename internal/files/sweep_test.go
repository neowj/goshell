package files

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestSweepFolder 是真实文件的兼容性巡检：默认跳过，设置 GOSHELL_SWEEP=1 才跑。
// 它依赖本机目录，不适合当作回归测试。
func TestSweepFolder(t *testing.T) {
	if os.Getenv("GOSHELL_SWEEP") == "" {
		t.Skip("设置 GOSHELL_SWEEP=1 跑真实目录巡检")
	}
	dir := filepath.Join(os.Getenv("HOME"), "Desktop", "出差入职")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Skip(err)
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	svc := NewService()
	for _, name := range names {
		path := filepath.Join(dir, name)
		kind := KindOf(path)
		start := time.Now()
		var summary string
		if kind == "text" {
			doc, err := svc.Read(path)
			if err != nil {
				summary = "ERR " + err.Error()
			} else {
				summary = "text " + itoa(len(doc.Content)) + "B"
			}
		} else {
			pv, err := svc.Preview(path)
			if err != nil {
				summary = "ERR " + err.Error()
			} else {
				summary = pv.Kind + " html=" + itoa(len(pv.HTML)/1024) + "KB"
				if pv.Note != "" {
					summary += " note=" + pv.Note
				}
			}
		}
		t.Logf("%-46s %-6s %6dms  %s", name, kind, time.Since(start).Milliseconds(), summary)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
