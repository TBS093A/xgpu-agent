package pyenv

import "strings"

const (
	// DefaultPythonVersion is the default CPython minor version provisioned for native AI workloads.
	// Matches XGPU_PYTHON_VERSIONS default ("3.12") in xgpu-backend.
	DefaultPythonVersion = "3.12"
	// DefaultTorchVersion matches images/inference and xgpu-backend python_runtime.TORCH_VERSION.
	DefaultTorchVersion = "2.5.1"
)

// DefaultAIPackages lists the pinned Python packages required by all xgpu AI & distributed
// workloads (batch-inference, inference-server, image-generation, lora-finetune, pytorch-ddp,
// diloco). Kept in exact lockstep with images/inference/requirements.txt (verified by unit test).
var DefaultAIPackages = []string{
	"torchvision==0.20.1",
	"torchaudio==2.5.1",
	"transformers==5.5.4",
	"tokenizers==0.22.2",
	"diffusers==0.37.0",
	"accelerate==1.15.0",
	"sentencepiece==0.2.0",
	"protobuf==5.28.3",
	"safetensors==0.7.0",
	"pillow==11.0.0",
	"peft==0.18.1",
	"bitsandbytes==0.49.2",
	"datasets==4.8.0",
	"trl==1.0.0",
}

// DefaultAIRuntime returns the canonical Python runtime specification for all AI workloads.
func DefaultAIRuntime(version string) Runtime {
	v := strings.TrimSpace(version)
	if v == "" {
		v = DefaultPythonVersion
	}
	pkgs := make([]string, len(DefaultAIPackages))
	copy(pkgs, DefaultAIPackages)
	return Runtime{
		Version:  v,
		Torch:    DefaultTorchVersion,
		Packages: pkgs,
	}
}
