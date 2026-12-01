package healthcheck

import "testing"

func TestEval(t *testing.T) {
	healthy := map[string]any{"status": map[string]any{"phase": "healthy", "replicas": int64(2), "readyReplicas": int64(2)}}
	noStatus := map[string]any{"metadata": map[string]any{"name": "x"}}

	tests := []struct {
		name    string
		expr    string
		obj     map[string]any
		want    bool
		wantErr bool
	}{
		{"passes", "has(status.phase) && status.phase == 'healthy'", healthy, true, false},
		{"missing status is not an error with has", "has(status.phase) && status.phase == 'healthy'", noStatus, false, false},
		{"missing field is an error", "status.readyReplicas == status.replicas", noStatus, false, true},
		{"object root", "object.metadata.name == 'x'", noStatus, true, false},
		{"non-bool result", "status.phase", healthy, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prg, err := Compile(tt.expr)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Eval(prg, tt.obj)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("got %v, err %v; want %v, err %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestCompileRejects(t *testing.T) {
	for _, expr := range []string{"status.phase ==", "unknown.x == 1", "1 + 1"} {
		if _, err := Compile(expr); err == nil {
			t.Errorf("Compile(%q) succeeded, want error", expr)
		}
	}
}
