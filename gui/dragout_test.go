package main

import (
	"os"
	"strings"
	"testing"

	"cn.cpoet.patch.assistant/internal/tree"
)

// 拖出时 Node 名字来自包内条目，可能带 Windows 不允许的字符。
// 这里钉住替换规则：不改的话 os.Create 直接失败，用户只看到"拖不出去"。
func TestSafeFileName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"index.js", "index.js"},
		{"a:b?c*d.txt", "a_b_c_d.txt"},
		{`dir\file.txt`, "dir_file.txt"},
		{"a|b<c>d.txt", "a_b_c_d.txt"},
		{"tab\there.txt", "tab_here.txt"},
		{"trailing. ", "trailing"}, // 结尾的点和空格会被系统丢掉
		{"...", "file"},            // 清完什么都不剩
		{"CON", "_CON"},            // 设备名，建不出文件
		{"con.txt", "_con.txt"},    // 判的是第一个点之前的部分
		{"COM1.log", "_COM1.log"},
		{"COM0.log", "COM0.log"}, // COM0 不是设备名
		{"正常名字.txt", "正常名字.txt"}, // 中文原样保留
	}
	for _, c := range cases {
		if got := safeFileName(c.in); got != c.want {
			t.Errorf("safeFileName(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// 超长名字要截断，否则 NTFS 建不出来。
func TestSafeFileNameTruncates(t *testing.T) {
	long := strings.Repeat("a", 400)
	got := safeFileName(long)
	if len([]rune(got)) != 120 {
		t.Errorf("超长名字应截到 120 个字符，实际 %d", len([]rune(got)))
	}
}

// 拖出先把内容落到临时文件，第二次拖出才删上一份 ——
// 松手之后立刻删有可能碰上"落点程序还没读完"。
func TestPrepareDragFile(t *testing.T) {
	CleanupDragTemp()
	defer CleanupDragTemp()

	n := &tree.Node{Name: "a:b.txt"}
	n.SetContent([]byte("hello 拖出"))

	first, err := prepareDragFile(n)
	if err != nil {
		t.Fatalf("prepareDragFile 失败: %v", err)
	}
	if got := filepathBase(first); got != "a_b.txt" {
		t.Errorf("落盘用的应该是净化后的名字，实际 %q", got)
	}
	body, err := os.ReadFile(first)
	if err != nil {
		t.Fatalf("读临时文件失败: %v", err)
	}
	if string(body) != "hello 拖出" {
		t.Errorf("内容不对: %q", string(body))
	}

	second, err := prepareDragFile(n)
	if err != nil {
		t.Fatalf("第二次 prepareDragFile 失败: %v", err)
	}
	if second == first {
		t.Fatalf("两次拖出应该各用各的目录，实际都是 %q", first)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Errorf("上一次的临时文件应该被删掉，stat 结果: %v", err)
	}
}

// 退出时要把临时目录清干净。
func TestCleanupDragTempRemovesLast(t *testing.T) {
	CleanupDragTemp()

	n := &tree.Node{Name: "keep.txt"}
	n.SetContent([]byte("x"))
	file, err := prepareDragFile(n)
	if err != nil {
		t.Fatalf("prepareDragFile 失败: %v", err)
	}

	CleanupDragTemp()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("CleanupDragTemp 之后临时文件应该没了，stat 结果: %v", err)
	}
	if _, err := os.Stat(dragTempBase()); !os.IsNotExist(err) {
		t.Errorf("CleanupDragTemp 之后临时目录应该没了，stat 结果: %v", err)
	}
}

func filepathBase(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[i+1:]
	}
	return p
}
