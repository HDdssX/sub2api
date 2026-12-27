package service

import (
	"cmp"
	"slices"
)

// jsonSpanEdit 表示将请求体 body[start:end]（原内容必须与 originalRaw 一致）替换为 replacement。
type jsonSpanEdit struct {
	start       int
	end         int
	originalRaw string
	replacement string
}

func compareJSONSpanEditStart(a, b jsonSpanEdit) int {
	return cmp.Compare(a.start, b.start)
}

// applyJSONSpanEdits 在单次线性遍历和单次输出缓冲分配内完成多处互不重叠的 JSON 字节区间替换。
// 不会原地修改传入的 body；若无需修改则原样返回 body。
func applyJSONSpanEdits(body []byte, edits []jsonSpanEdit) ([]byte, bool) {
	if len(edits) == 0 {
		return body, true
	}
	if !slices.IsSortedFunc(edits, compareJSONSpanEditStart) {
		slices.SortFunc(edits, compareJSONSpanEditStart)
	}
	newLen := len(body)
	last := 0
	for _, edit := range edits {
		spanLen := edit.end - edit.start
		if edit.start <= 0 || edit.start < last || edit.end > len(body) ||
			spanLen != len(edit.originalRaw) || string(body[edit.start:edit.end]) != edit.originalRaw {
			return nil, false
		}
		newLen += len(edit.replacement) - spanLen
		last = edit.end
	}
	if newLen < 0 {
		return nil, false
	}
	out := make([]byte, 0, newLen)
	last = 0
	for _, edit := range edits {
		out = append(out, body[last:edit.start]...)
		out = append(out, edit.replacement...)
		last = edit.end
	}
	out = append(out, body[last:]...)
	return out, true
}
