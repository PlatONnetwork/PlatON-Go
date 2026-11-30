package vm

import (
	"bytes"
	"context"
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

// readSimulationWasmModule bounds the resources declared by RPC-supplied code
// before Wagon populates its memory, tables and locals.
func readSimulationWasmModule(ctx context.Context, code []byte) (*lru.WasmModule, error) {
	if ctx.Err() != nil {
		return nil, ErrAbort
	}
	m, err := wasm.DecodeModule(bytes.NewReader(code))
	if err != nil {
		return nil, err
	}
	const (
		pageSize        = 64 * 1024
		maxTableEntries = memoryLimit / 4
		maxLocalEntries = memoryLimit / 8
	)
	if m.Memory != nil {
		if len(m.Memory.Entries) > 1 {
			return nil, exec.ErrMultipleLinearMemories
		}
		if len(m.Memory.Entries) == 1 && uint64(m.Memory.Entries[0].Limits.Initial)*pageSize > memoryLimit {
			return nil, fmt.Errorf("WASM initial memory exceeds %d bytes", memoryLimit)
		}
	}
	if m.Table != nil {
		if len(m.Table.Entries) > 1 {
			return nil, fmt.Errorf("multiple WASM tables")
		}
		if len(m.Table.Entries) == 1 && m.Table.Entries[0].Limits.Initial > maxTableEntries {
			return nil, ErrWASMSimulationLimit
		}
	}
	var dataGrowth, tableGrowth wasmSegmentGrowth
	if m.Data != nil {
		for _, segment := range m.Data.Entries {
			if err := dataGrowth.check(m, segment.Offset, len(segment.Data), memoryLimit); err != nil {
				return nil, err
			}
		}
	}
	if m.Elements != nil {
		for _, segment := range m.Elements.Entries {
			if err := tableGrowth.check(m, segment.Offset, len(segment.Elems), maxTableEntries); err != nil {
				return nil, err
			}
		}
	}
	if m.Code != nil {
		if len(m.Code.Bodies) != 0 && (m.Function == nil || m.Types == nil || len(m.Function.Types) != len(m.Code.Bodies)) {
			return nil, fmt.Errorf("invalid WASM function declarations")
		}
		var locals uint64
		for i, fn := range m.Code.Bodies {
			if ctx.Err() != nil {
				return nil, ErrAbort
			}
			functionType := m.Function.Types[i]
			if uint64(functionType) >= uint64(len(m.Types.Entries)) {
				return nil, fmt.Errorf("invalid WASM function type")
			}
			locals += uint64(len(m.Types.Entries[functionType].ParamTypes))
			for _, entry := range fn.Locals {
				locals += uint64(entry.Count)
			}
			if locals > maxLocalEntries {
				return nil, fmt.Errorf("WASM locals exceed %d entries", maxLocalEntries)
			}
			// The disassembler reads branch targets before allocating for them.
			if _, err := disasm.Disassemble(fn.Code); err != nil {
				return nil, err
			}
		}
	}
	if ctx.Err() != nil {
		return nil, ErrAbort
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
			return ErrWASMSimulationLimit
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
