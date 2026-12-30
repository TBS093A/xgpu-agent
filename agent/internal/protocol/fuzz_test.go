package protocol

import (
	"encoding/json"
	"testing"
)

func FuzzDecodeHeartbeatResponse(f *testing.F) {
	f.Add([]byte(`{"assignments":[],"cancel":[],"checkpoint_requests":[],"provisions":[]}`))
	f.Add([]byte(`{"assignments":[{"attempt_id":42,"job_id":"j1","workload_type":"lora-finetune","command":["python","-c","pass"],"inputs":[{"url":"http://x","path":"/work/in/a"}],"outputs":{"local_dir":"/work/out","prefix":"p/"}}],"cancel":[7]}`))
	f.Add([]byte(`{`))
	f.Add([]byte(`null`))
	f.Add([]byte(`[]`))

	f.Fuzz(func(t *testing.T, data []byte) {
		var resp HeartbeatResponse
		if err := json.Unmarshal(data, &resp); err == nil {
			// Round-trip marshaling must never panic on any decoded structure.
			_, _ = json.Marshal(resp)
		}
	})
}

func FuzzDecodeAssignment(f *testing.F) {
	f.Add([]byte(`{"attempt_id":1,"job_id":"abc","task_id":2,"workload_type":"blender-render","image":"img:1","command":["blender"],"requirements":{"gpu":true,"min_gpu_memory_mb":4096},"progress":{"pattern":"Fra:(\\d+)","kind":"frame","frame_start":1,"frame_end":10}}`))
	f.Add([]byte(`{"attempt_id":-1,"inputs":[{"url":"","path":"../../etc/passwd"}]}`))
	f.Add([]byte(`{"command":null,"env":{"K":"V"}}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		var asgn Assignment
		if err := json.Unmarshal(data, &asgn); err == nil {
			_, _ = json.Marshal(asgn)
		}
	})
}
