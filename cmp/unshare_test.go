package cmp_test

import (
	"reflect"
	"testing"

	"github.com/Shougo/goda-cmp.vim/cmp"
)

type sharedParams struct {
	Markers []string          `json:"markers"`
	Max     *int              `json:"max"`
	Envs    map[string]string `json:"envs"`
}

func newSharedParams() sharedParams {
	return sharedParams{Markers: []string{".git", ".vscode"}, Max: new(1000), Envs: map[string]string{"A": "1"}}
}

// PatchParams leaves the params patched as they are.
func TestPatchParamsUnshared(t *testing.T) {
	base := newSharedParams()
	p, err := cmp.PatchParams(base, cmp.Params{"markers": []string{"go.mod"}, "max": 10, "envs": map[string]any{"B": "2"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := newSharedParams(); !reflect.DeepEqual(base, want) {
		t.Errorf("the base became %+v (max %d)", base, *base.Max)
	}
	if !reflect.DeepEqual(p.Markers, []string{"go.mod"}) || *p.Max != 10 || len(p.Envs) != 2 {
		t.Errorf("%+v", p)
	}
}
