package config

import "testing"

func FuzzParseConfig(f *testing.F) {
	f.Add([]byte(`{"roles":{"a":{"backend":"pi"}}}`))
	f.Add([]byte(`{"max_concurrent":3,"min_available_mb":256,"sandbox":{"enabled":true,"allowed_workdir_roots":["/workspace/example"]},"roles":{"scout":{"backend":"scout","api_family":"openai","base_url":"https://api.example.test/v1","model":"example-model","readonly":true}}}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{"roles":null}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > MaxConfigBytes+16 {
			t.Skip()
		}
		cfg, err := Parse(data)
		if err == nil && len(cfg.Roles) == 0 {
			t.Fatal("accepted config without roles")
		}
	})
}
