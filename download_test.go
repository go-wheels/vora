package vora

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-wheels/vora/internal/protocol"
)

func TestDownloadName(t *testing.T) {
	for input, want := range map[string]string{
		"林间 🎬 (1).mp4":                    "林间 🎬 (1).mp4",
		"../private/文件.pdf":               "文件.pdf",
		`C:\Users\name\2026 计划.docx`:      "2026 计划.docx",
		"\r\nX: evil\u202egpj.exe":        "__X_ evil_gpj.exe",
		" a<\">|?*.txt. ":                 "a______.txt",
		"\x00a\u2028b\u2029":              "_a_b_",
		" . . ":                           "download",
		"..":                              "download",
		"folder/":                         "download",
		"nUL.txt":                         "_nUL.txt",
		"cOm1 .zip":                       "_cOm1 .zip",
		"notes":                           "notes",
		strings.Repeat("名", 100) + ".mp4": strings.Repeat("名", 58) + ".mp4",
		strings.Repeat("a", 200) + ".txt": strings.Repeat("a", 176) + ".txt",
		"CON" + strings.Repeat(" ", 180) + "report.txt": "_CON.txt",
	} {
		got := downloadName(input)
		if got != want || len(got) > 180 || !utf8.ValidString(got) {
			t.Errorf("downloadName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestDownloadNameIsolation(t *testing.T) {
	m, c, ctx := testMedia(t)
	other := context.WithValue(ctx, who{}, Principal{"space2", "u2"})
	a := readyAsset(t, m, c, ctx)
	b := readyAsset(t, m, c, other)
	if _, ok := protocol.OriginalID(a.key); !ok || a.key != b.key || a.ID == b.ID {
		t.Fatal("expected one original shared by two assets")
	}
	request(t, m, other, "POST", "/assets/"+a.ID+"/download", "", 404, nil)
	check := func(ctx context.Context, asset Asset, want string) {
		t.Helper()
		var ticket Ticket
		request(t, m, ctx, "POST", "/assets/"+asset.ID+"/download", "", 200, &ticket)
		if !strings.HasSuffix(ticket.URL, "/"+a.key+"/"+hex.EncodeToString([]byte(want))) {
			t.Errorf("wrong name in download ticket for asset %s", asset.ID)
		}
	}
	check(ctx, a, a.Name)
	name := "../租户甲/年度汇总.xlsx"
	_, err := m.Update(ctx, a.ID, AssetChanges{Name: &name})
	must(t, err)
	check(ctx, a, "年度汇总.xlsx")
	check(other, b, b.Name)
	check(ctx, a, "年度汇总.xlsx")
}
