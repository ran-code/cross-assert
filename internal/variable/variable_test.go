package variable

import (
	"reflect"
	"testing"
)

func TestSplitExtractPath(t *testing.T) {
	cases := []struct {
		in      string
		wantSrc ExtractSource
		wantRest string
		wantErr bool
	}{
		{"$.body.orderId", SrcRespBody, "orderId", false},
		{"$.header.content-type", SrcRespHeader, "content-type", false},
		{"$.body", SrcRespBody, "", false},
		{"$.header.X-Trace", SrcRespHeader, "X-Trace", false},
		{"orderId", "", "", true},
		{"$.request.body", "", "", true},
		{"$body.x", "", "", true},
	}
	for _, c := range cases {
		src, rest, err := SplitExtractPath(c.in)
		if (err != nil) != c.wantErr || src != c.wantSrc || rest != c.wantRest {
			t.Errorf("SplitExtractPath(%q) = (%q,%q,%v)，期望 (%q,%q,err=%v)", c.in, src, rest, err, c.wantSrc, c.wantRest, c.wantErr)
		}
	}
}

func TestExtract(t *testing.T) {
	root := map[string]any{
		"orderId": "ORDER-1",
		"items":   []any{map[string]any{"id": 1}, map[string]any{"id": 2}},
		"nested":  map[string]any{"a": map[string]any{"b": "deep"}},
	}
	cases := []struct {
		path string
		want any
		ok   bool
	}{
		{"orderId", "ORDER-1", true},
		{"items[0].id", 1, true},
		{"items[1].id", 2, true},
		{"nested.a.b", "deep", true},
		{"items[9].id", nil, false},
		{"missing", nil, false},
		{"items.x", nil, false},
		{"items[bad]", nil, false},
	}
	for _, c := range cases {
		got, ok := Extract(root, c.path)
		if ok != c.ok || (ok && !reflect.DeepEqual(got, c.want)) {
			t.Errorf("Extract(%q) = (%v,%v)，期望 (%v,%v)", c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestCaseRefs(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"{{pay-01.orderId}}", []string{"pay-01"}},
		{"{{pay-01.orderId}} 和 {{pay-02.id}} 再来 {{pay-01.x}}", []string{"pay-01", "pay-02"}},
		{"{{uuid}}{{items[0].id}}{{traceId}}", nil},
	}
	for _, c := range cases {
		got := CaseRefs(c.in)
		if len(got) == 0 && len(c.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("CaseRefs(%q) = %v，期望 %v", c.in, got, c.want)
		}
	}
}

func TestValidateString(t *testing.T) {
	known := map[string]bool{"traceId": true, "orderId": true}
	caseIDs := map[string]bool{"pay-01": true}
	cases := []struct {
		in      string
		wantErr bool
	}{
		{"{{traceId}}", false},
		{"ORDER-{{orderId}}", false},
		{"{{pay-01.orderId}}", false},
		{"{{undefinedVar}}", true},
		{"{{pay-99.orderId}}", true},
		{"{{uuid}}", false},
	}
	for _, c := range cases {
		err := ValidateString(c.in, known, caseIDs)
		if (err != nil) != c.wantErr {
			t.Errorf("ValidateString(%q) err=%v，期望 wantErr=%v", c.in, err, c.wantErr)
		}
	}
}
