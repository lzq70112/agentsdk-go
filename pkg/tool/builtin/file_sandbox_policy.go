package toolbuiltin

import "github.com/lzq70112/agentsdk-go/pkg/sandbox"

// SandboxPolicy 返回各文件工具内置的 FS 策略（票 02：api 层把
// additionalDirectories Allow 进同一策略面，与沙箱 Manager 同源；无策略
// 返回 nil）。glob/grep 自持 policy 字段不走 fileSandbox。

func (r *ReadTool) SandboxPolicy() sandbox.FileSystemPolicy {
	if r == nil {
		return nil
	}
	return r.base.SandboxPolicy()
}

func (w *WriteTool) SandboxPolicy() sandbox.FileSystemPolicy {
	if w == nil {
		return nil
	}
	return w.base.SandboxPolicy()
}

func (e *EditTool) SandboxPolicy() sandbox.FileSystemPolicy {
	if e == nil {
		return nil
	}
	return e.base.SandboxPolicy()
}

func (n *NotebookEditTool) SandboxPolicy() sandbox.FileSystemPolicy {
	if n == nil {
		return nil
	}
	return n.base.SandboxPolicy()
}

func (v *ViewImageTool) SandboxPolicy() sandbox.FileSystemPolicy {
	if v == nil {
		return nil
	}
	return v.base.SandboxPolicy()
}

func (g *GlobTool) SandboxPolicy() sandbox.FileSystemPolicy {
	if g == nil {
		return nil
	}
	return g.policy
}

func (g *GrepTool) SandboxPolicy() sandbox.FileSystemPolicy {
	if g == nil {
		return nil
	}
	return g.policy
}
