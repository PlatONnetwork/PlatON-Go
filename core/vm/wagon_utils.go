package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/PlatONnetwork/wagon/disasm"
	"github.com/PlatONnetwork/wagon/exec"
	wagonValidate "github.com/PlatONnetwork/wagon/validate"
	"github.com/PlatONnetwork/wagon/wasm"

	"github.com/PlatONnetwork/PlatON-Go/common"
	"github.com/PlatONnetwork/PlatON-Go/core/lru"
	"github.com/PlatONnetwork/PlatON-Go/rlp"
)

var simulationWasmCompilations = make(chan struct{}, 2)
var errWasmModuleLimit = errors.New("WASM module resource limit exceeded")

func compileSimulationWasm(ctx context.Context, code []byte) (*lru.WasmModule, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case simulationWasmCompilations <- struct{}{}:
	case <-ctx.Done():
		return nil, ErrAbort
	}
	// The compilation may finish after its request has returned.
	code = common.CopyBytes(code)
	type result struct {
		module *lru.WasmModule
		err    error
	}
	done := make(chan result, 1)
	go func() {
		var res result
		defer func() {
			if recover() != nil {
				res = result{err: fmt.Errorf("invalid WASM module")}
			}
			<-simulationWasmCompilations
			done <- res
		}()
		res.module, res.err = readSimulationWasmModule(ctx, code)
	}()
	select {
	case res := <-done:
		return res.module, res.err
	case <-ctx.Done():
		return nil, ErrAbort
	}
}

func ReadWasmModule(Code []byte, verify bool) (*exec.CompiledModule, error) {
	m, err := wasm.ReadModule(bytes.NewReader(Code), func(name string) (*wasm.Module, error) {
		switch name {
		case "env":
			return NewHostModule(), nil
		}
		return nil, fmt.Errorf("module %q unknown", name)
	})
	if err != nil {
		return nil, err
	}

	if verify {
		err = wagonValidate.VerifyModule(m)
		if err != nil {
			return nil, err
		}
	}

	compiled, err := exec.CompileModule(m)

	if err != nil {
		return nil, err
	}

	return compiled, nil
}

func readSimulationWasmModule(ctx context.Context, code []byte) (*lru.WasmModule, error) {
	if err := checkWasmModuleResources(ctx, code); err != nil {
		if err == errWasmModuleLimit {
			return nil, ErrWASMSimulationLimit
		}
		return nil, err
	}
	module, err := ReadWasmModule(code, true)
	if err != nil {
		return nil, err
	}
	var frameBytes uint64
	for _, fn := range module.RawModule.FunctionIndexSpace {
		if ctx.Err() != nil {
			return nil, ErrAbort
		}
		if fn.IsHost() {
			continue
		}
		body, err := disasm.NewDisassembly(fn, module.RawModule)
		if err != nil {
			return nil, err
		}
		entries := uint64(body.MaxDepth) + uint64(len(fn.Sig.ParamTypes)) + 1
		for _, local := range fn.Body.Locals {
			entries += uint64(local.Count)
		}
		frameBytes = max(frameBytes, entries*8)
	}
	return &lru.WasmModule{Module: module, FrameBytes: frameBytes}, nil
}

// checkWasmModuleResources decodes declarations before Wagon populates memory,
// tables or locals. Consensus callers use a context without a deadline.
func checkWasmModuleResources(ctx context.Context, code []byte) error {
	if ctx.Err() != nil {
		return ErrAbort
	}
	m, err := wasm.DecodeModule(bytes.NewReader(code))
	if err != nil {
		return err
	}
	const (
		pageSize        = 64 * 1024
		maxTableEntries = memoryLimit / 4
		maxLocalEntries = memoryLimit / 8
	)
	if m.Memory != nil {
		if len(m.Memory.Entries) > 1 {
			return exec.ErrMultipleLinearMemories
		}
		if len(m.Memory.Entries) == 1 && uint64(m.Memory.Entries[0].Limits.Initial)*pageSize > memoryLimit {
			return fmt.Errorf("WASM initial memory exceeds %d bytes", memoryLimit)
		}
	}
	if m.Table != nil {
		if len(m.Table.Entries) > 1 {
			return fmt.Errorf("multiple WASM tables")
		}
		if len(m.Table.Entries) == 1 && m.Table.Entries[0].Limits.Initial > maxTableEntries {
			return errWasmModuleLimit
		}
	}
	var dataGrowth, tableGrowth wasmSegmentGrowth
	if m.Data != nil {
		for _, segment := range m.Data.Entries {
			if err := dataGrowth.check(m, segment.Offset, len(segment.Data), memoryLimit); err != nil {
				return err
			}
		}
	}
	if m.Elements != nil {
		for _, segment := range m.Elements.Entries {
			if err := tableGrowth.check(m, segment.Offset, len(segment.Elems), maxTableEntries); err != nil {
				return err
			}
		}
	}
	if m.Code != nil {
		if len(m.Code.Bodies) != 0 && (m.Function == nil || m.Types == nil || len(m.Function.Types) != len(m.Code.Bodies)) {
			return fmt.Errorf("invalid WASM function declarations")
		}
		var locals uint64
		for i, fn := range m.Code.Bodies {
			if ctx.Err() != nil {
				return ErrAbort
			}
			functionType := m.Function.Types[i]
			if uint64(functionType) >= uint64(len(m.Types.Entries)) {
				return fmt.Errorf("invalid WASM function type")
			}
			locals += uint64(len(m.Types.Entries[functionType].ParamTypes))
			for _, entry := range fn.Locals {
				locals += uint64(entry.Count)
			}
			if locals > maxLocalEntries {
				return fmt.Errorf("WASM locals exceed %d entries", maxLocalEntries)
			}
			// Reject truncated branch tables before Wagon validation allocates them.
			if _, err := disasm.Disassemble(fn.Code); err != nil {
				return err
			}
		}
	}
	if ctx.Err() != nil {
		return ErrAbort
	}
	return nil
}

// Wagon reallocates and copies its initialized data when a segment extends it.
type wasmSegmentGrowth struct {
	length, total uint64
}

func (g *wasmSegmentGrowth) check(m *wasm.Module, expr []byte, size int, limit uint64) error {
	v, err := m.ExecInitExpr(expr)
	if err != nil {
		return err
	}
	offset, ok := v.(int32)
	end := uint64(offset) + uint64(size)
	if !ok || offset < 0 || end > limit {
		return fmt.Errorf("WASM segment exceeds its initialization limit")
	}
	if end > g.length {
		g.length = end
		g.total += end
		if g.total > 4*limit {
			return errWasmModuleLimit
		}
	}
	return nil
}

func decodeFuncAndParams(input []byte) (uint64, []byte, error) {
	content, _, err := rlp.SplitList(input)
	if nil != err {
		return 0, nil, fmt.Errorf("failed to decode input funcName and params: %v", err)
	}

	funcName, params, err := rlp.SplitString(content)
	if nil != err {
		return 0, nil, fmt.Errorf("failed to decode input funcName and params: %v", err)
	}
	return common.BytesToUint64(funcName), params, nil
}
