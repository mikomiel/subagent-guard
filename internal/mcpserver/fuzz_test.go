package mcpserver

import (
	"encoding/json/jsontext"
	"testing"
)

func FuzzDecodeArgs(f *testing.F) {
	f.Add([]byte(`{"role":"scout","workdir":"/workspace/example","prompt":"inspect","wait_memory":true}`))
	f.Add([]byte(`{"run_id":"r1","run_ids":["a","b"],"mode":"all","timeout_ms":1000}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var spawn struct {
			Role       jsontext.Value `json:"role"`
			Workdir    jsontext.Value `json:"workdir"`
			Prompt     jsontext.Value `json:"prompt"`
			WaitMemory jsontext.Value `json:"wait_memory"`
		}
		if err := decodeArgs(raw, &spawn); err == nil {
			_, _ = decodeRequiredString(spawn.Role, "role")
			_, _ = decodeRequiredString(spawn.Workdir, "workdir")
			_, _ = decodeOptionalString(spawn.Prompt)
			_, _ = decodeBoolDefault(spawn.WaitMemory, false)
		}

		var wait struct {
			RunID     jsontext.Value `json:"run_id"`
			RunIDs    jsontext.Value `json:"run_ids"`
			Mode      jsontext.Value `json:"mode"`
			TimeoutMS jsontext.Value `json:"timeout_ms"`
		}
		if err := decodeArgs(raw, &wait); err == nil {
			_, _ = decodeOptionalString(wait.RunID)
			_, _ = decodeOptionalStringSlice(wait.RunIDs)
			_, _ = decodeOptionalString(wait.Mode)
			_, _ = decodeStrictIntDefault(wait.TimeoutMS, defaultWaitTimeoutMS)
		}
	})
}
