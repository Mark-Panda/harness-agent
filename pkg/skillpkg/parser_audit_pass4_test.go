package skillpkg

import (
	"archive/zip"
	"bytes"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParseZipRejectsSymlinkAndEnforcesStreamingTotalBytes(t *testing.T) {
	// 1. Symlink entry must be rejected via fs.ModeSymlink.
	var symBuf bytes.Buffer
	zw := zip.NewWriter(&symBuf)
	header := &zip.FileHeader{Name: "references/link.txt", Method: zip.Deflate}
	header.SetMode(fs.ModeSymlink | 0o777)
	w, err := zw.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("/etc/passwd"))
	skillWriter, err := zw.Create("SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = skillWriter.Write([]byte("# Demo\n\nBody"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseZip(symBuf.Bytes(), "demo"); !errors.Is(err, ErrInvalidPackage) {
		t.Fatalf("symlink zip error = %v, want ErrInvalidPackage", err)
	}

	// 2. Highly compressible files exceeding MaxTotalBytes must fail immediately while streaming.
	var bigBuf bytes.Buffer
	zwBig := zip.NewWriter(&bigBuf)
	sw, _ := zwBig.Create("SKILL.md")
	_, _ = sw.Write([]byte("# Demo\n\nBody"))
	chunk := bytes.Repeat([]byte("A"), MaxFileBytes)
	for i := 0; i < 12; i++ {
		fw, err := zwBig.Create("references/part-" + string(rune('a'+i)) + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(chunk)
	}
	if err := zwBig.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseZip(bigBuf.Bytes(), "demo"); !errors.Is(err, ErrInvalidPackage) {
		t.Fatalf("oversized zip error = %v, want ErrInvalidPackage", err)
	}
}

func TestParseMarkdownUTF8SafeTruncationAndIndentedFrontmatterDivider(t *testing.T) {
	// 1. Indented "---" inside YAML block scalar must not prematurely close frontmatter.
	md := "---\nname: demo-skill\ndescription: |-\n  第一行说明\n  ---\n  第二行说明\n---\n# Demo\n\n正文内容\n"
	pkg, err := ParseMarkdown([]byte(md), "fallback")
	if err != nil {
		t.Fatalf("ParseMarkdown() error = %v", err)
	}
	if !strings.Contains(pkg.Description, "第二行说明") {
		t.Fatalf("Description truncated early on indented divider: %q", pkg.Description)
	}

	// 2. Oversized Chinese description/body must stay valid UTF-8 after truncation.
	longDesc := strings.Repeat("汉", MaxDescriptionLength) // 3*MaxDescriptionLength bytes
	longBody := strings.Repeat("文", MaxPromptBytes)
	bigMD := "---\nname: utf8-skill\ndescription: \"" + longDesc + "\"\n---\n" + longBody
	bigPkg, err := ParseMarkdown([]byte(bigMD), "fallback")
	if err != nil {
		t.Fatalf("ParseMarkdown(long utf8) error = %v", err)
	}
	if !utf8.ValidString(bigPkg.Description) || len(bigPkg.Description) > MaxDescriptionLength {
		t.Fatalf("invalid truncated Description: valid=%v len=%d", utf8.ValidString(bigPkg.Description), len(bigPkg.Description))
	}
	if !utf8.ValidString(bigPkg.PromptTemplate) || len(bigPkg.PromptTemplate) > MaxPromptBytes {
		t.Fatalf("invalid truncated PromptTemplate: valid=%v len=%d", utf8.ValidString(bigPkg.PromptTemplate), len(bigPkg.PromptTemplate))
	}
}
