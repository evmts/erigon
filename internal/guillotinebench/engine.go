//go:build cgo && guillotinebench

// Package guillotinebench loads Guillotine for isolated Osaka bytecode benchmarks.
package guillotinebench

/*
#cgo CFLAGS: -O3
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdlib.h>
// Header from evmts/guillotine at 50df26d6f4bb2dac581a9971fbc1f05ba9726287 (MIT).
#include "evmc_guillotine.h"

static struct evmc_vm* connect_engine(void* handle) {
    struct evmc_vm* (*create)(void) = dlsym(handle, "evmc_create_guillotine");
    if (create == NULL) return NULL;

    struct evmc_vm* vm = create();
    if (vm == NULL) return NULL;
    if (vm->abi_version != EVMC_ABI_VERSION ||
        (vm->get_capabilities(vm) & EVMC_CAPABILITY_EVM1) == 0 ||
        vm->set_option(vm, "fusion", "1") != EVMC_SET_OPTION_SUCCESS ||
        vm->set_option(vm, "cold_tier0", "1") != EVMC_SET_OPTION_SUCCESS ||
        vm->set_option(vm, "jit", "0") != EVMC_SET_OPTION_SUCCESS) {
        vm->destroy(vm);
        return NULL;
    }
    return vm;
}

static struct evmc_result execute(
    struct evmc_vm* vm, const uint8_t* code, size_t code_len,
    const uint8_t* input, size_t input_len, int64_t gas
) {
    struct evmc_message msg = {
        .kind = EVMC_CALL, .gas = gas,
        .input_data = input, .input_size = input_len
    };
    return vm->execute(vm, NULL, NULL, EVMC_OSAKA, &msg, code, code_len);
}

static void release_result(const struct evmc_result* result) {
    if (result->release != NULL) result->release(result);
}

static void destroy_engine(struct evmc_vm* vm) { vm->destroy(vm); }
*/
import "C"

import (
	"errors"
	"fmt"
	"math"
	"unsafe"
)

var (
	ErrOutOfGas = errors.New("Guillotine EVMC frame ran out of gas")
	ErrRevert   = errors.New("Guillotine EVMC frame reverted")
)

// Engine owns one EVMC VM and its shared library. Callers use it serially.
type Engine struct {
	library unsafe.Pointer
	vm      *C.struct_evmc_vm
	code    map[string]struct{}
}

// Open checks bytecode once, before timing. Only opcodes that are independent of
// host state and the block/transaction environment are accepted.
func Open(path string, programs ...[]byte) (*Engine, error) {
	allowed := make(map[string]struct{}, len(programs))
	for _, code := range programs {
		for pc := 0; pc < len(code); pc++ {
			opcode := code[pc]
			switch {
			case opcode >= 0x60 && opcode <= 0x7f:
				pc += int(opcode - 0x5f)
			case opcode >= 0x80 && opcode <= 0x9f:
			case opcode <= 0x0b, opcode >= 0x10 && opcode <= 0x1d:
			case opcode == 0x20, opcode >= 0x35 && opcode <= 0x39:
			case opcode >= 0x50 && opcode <= 0x53, opcode >= 0x56 && opcode <= 0x5b:
			case opcode == 0x5e, opcode == 0x5f, opcode == 0xf3, opcode == 0xfd:
			default:
				return nil, fmt.Errorf("opcode %#x at pc %d requires an unsupported frame capability", opcode, pc)
			}
		}
		allowed[string(code)] = struct{}{}
	}
	pathString := C.CString(path)
	defer C.free(unsafe.Pointer(pathString))
	lib := C.dlopen(pathString, C.RTLD_NOW|C.RTLD_LOCAL)
	if lib == nil {
		return nil, fmt.Errorf("load EVMC library %q: %s", path, C.GoString(C.dlerror()))
	}
	vm := C.connect_engine(lib)
	if vm == nil {
		C.dlclose(lib)
		return nil, fmt.Errorf("load EVMC v12 factory and apply execution options: %s", path)
	}
	return &Engine{library: lib, vm: vm, code: allowed}, nil
}

func (e *Engine) Close() {
	C.destroy_engine(e.vm)
	C.dlclose(e.library)
	e.vm = nil
}

func (e *Engine) Run(code []byte, input []byte, gas uint64) ([]byte, uint64, error) {
	if _, ok := e.code[string(code)]; !ok {
		return nil, 0, errors.New("frame bytecode was not registered with Guillotine")
	}
	if gas > math.MaxInt64 {
		return nil, 0, fmt.Errorf("frame gas %d exceeds EVMC range", gas)
	}
	result := C.execute(e.vm, (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(code))), C.size_t(len(code)),
		(*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(input))), C.size_t(len(input)), C.int64_t(gas))
	defer C.release_result(&result)

	if result.gas_left < 0 || uint64(result.gas_left) > gas || result.gas_refund != 0 {
		return nil, 0, fmt.Errorf("invalid EVMC gas accounting (%d left, %d refund)", result.gas_left, result.gas_refund)
	}
	switch result.status_code {
	case C.EVMC_SUCCESS, C.EVMC_REVERT:
		if result.output_size > math.MaxInt32 || (result.output_size > 0 && result.output_data == nil) {
			return nil, 0, fmt.Errorf("invalid EVMC output size %d", result.output_size)
		}
		output := C.GoBytes(unsafe.Pointer(result.output_data), C.int(result.output_size))
		if result.status_code == C.EVMC_REVERT {
			return output, uint64(result.gas_left), ErrRevert
		}
		return output, uint64(result.gas_left), nil
	case C.EVMC_OUT_OF_GAS:
		return nil, 0, ErrOutOfGas
	default:
		return nil, 0, fmt.Errorf("Guillotine EVMC execution status %d", result.status_code)
	}
}
