package job

import (
	"errors"
	"testing"
)

type setDataObj struct {
	Data  struct{} `json:"data"`
	calls int
	err   error
}

func (o *setDataObj) Upd() error {
	o.calls++
	return o.err
}

func (o *setDataObj) WithArg(n int)     {}
func (o *setDataObj) WrongResult() bool { return false }

func TestCallNoArgMethod(t *testing.T) {
	okObj := &setDataObj{}
	if err := callNoArgMethod(okObj, "Upd"); err != nil {
		t.Fatalf("Upd: %v", err)
	}
	if okObj.calls != 1 {
		t.Fatalf("Upd calls = %d, want 1", okObj.calls)
	}

	failObj := &setDataObj{err: errors.New("update failed")}
	if err := callNoArgMethod(failObj, "Upd"); err == nil || err.Error() != "update failed" {
		t.Fatalf("Upd error = %v, want update failed", err)
	}

	if err := callNoArgMethod(okObj, "Missing"); err == nil {
		t.Fatal("expected missing method to fail")
	}
	if err := callNoArgMethod(okObj, "WithArg"); err == nil {
		t.Fatal("expected a method that requires arguments to fail")
	}
	if err := callNoArgMethod(okObj, "WrongResult"); err == nil {
		t.Fatal("expected a method with a non-error result to fail")
	}
}
