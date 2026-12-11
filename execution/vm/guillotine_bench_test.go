//go:build cgo && guillotinebench

package vm

import (
	"bytes"
	"errors"
	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/protocol/mdgas"
	"github.com/erigontech/erigon/execution/state"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm/evmtypes"
	"github.com/erigontech/erigon/internal/guillotinebench"
	"github.com/holiman/uint256"
	"os"
	"testing"
)

type guillotineFixture struct {
	name              string
	code, input, want []byte
	gas, used         uint64
	err               error
}

func guillotineFixtures() []guillotineFixture {
	input, want := make([]byte, 32), make([]byte, 32)
	input[31] = 41
	want[30], want[31] = 4, 41
	return []guillotineFixture{
		{name: "add-one", code: common.FromHex("5f356001015f5260205ff3"),
			input: input, want: common.LeftPadBytes([]byte{42}, 32), gas: 1_000_000, used: 24},
		{name: "add-loop-1024", code: common.FromHex("5f356104005b90600101906001900380600557505f5260205ff3"),
			input: input, want: want, gas: 1_000_000, used: 38_935},
		{name: "revert", code: common.FromHex("60015f5260205ffd"),
			want: common.LeftPadBytes([]byte{1}, 32), gas: 100, used: 16, err: ErrExecutionReverted},
		{name: "out-of-gas", code: common.FromHex("5f356104005b90600101906001900380600557505f5260205ff3"),
			input: input, gas: 100, used: 100, err: ErrOutOfGas},
		// Exact bytecode and 100M gas limit of loop3-100M from the upstream
		// BenchmarkSimpleLoop (execution/vm/runtime/runtime_bench_test.go).
		{name: "loop3-100M", code: common.FromHex("5b630102030464010203040550506500000000000056"),
			gas: 100_000_000, used: 100_000_000, err: ErrOutOfGas},
	}
}

func checkGuillotineResult(t testing.TB, fixture guillotineFixture, result []byte, used uint64, err error) {
	t.Helper()
	if !bytes.Equal(result, fixture.want) || used != fixture.used || !errors.Is(err, fixture.err) {
		t.Fatalf("%s: output %x, gas used %d, status %v; want output %x, gas used %d, status %v",
			fixture.name, result, used, err, fixture.want, fixture.used, fixture.err)
	}
}

func TestGuillotineFrameParity(t *testing.T) {
	for _, fixture := range guillotineFixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			for _, backend := range []string{"stock", "guillotine"} {
				call := newGuillotineFrameExample(t, fixture, backend)
				output, used, err := call()
				checkGuillotineResult(t, fixture, output, used, err)
				t.Logf("%s output=%x gas_used=%d status=%v", backend, output, used, err)
			}
		})
	}
}

func BenchmarkGuillotineFrame(b *testing.B) {
	backend := os.Getenv("EVM_BACKEND")
	for _, fixture := range guillotineFixtures() {
		if fixture.name == "revert" || fixture.name == "out-of-gas" {
			continue
		}
		b.Run(fixture.name, func(b *testing.B) {
			run := newGuillotineFrameExample(b, fixture, backend)
			warmups := 128
			if fixture.name == "loop3-100M" {
				warmups = 2
			}
			for range warmups {
				output, used, err := run()
				checkGuillotineResult(b, fixture, output, used, err)
			}
			var output []byte
			var used uint64
			var err error
			for b.Loop() {
				output, used, err = run()
			}
			checkGuillotineResult(b, fixture, output, used, err)
		})
	}
}

func guillotineConfig(tb testing.TB, code []byte, backend string) Config {
	tb.Helper()
	if backend == "stock" {
		return Config{}
	}
	if backend != "guillotine" {
		tb.Fatalf("EVM_BACKEND must be stock or guillotine, got %q", backend)
	}
	library := os.Getenv("GUILLOTINE_EVMC_LIB")
	if library == "" {
		tb.Fatal("set GUILLOTINE_EVMC_LIB to the absolute path of the Guillotine EVMC v12 library")
	}
	engine, err := guillotinebench.Open(library, code)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(engine.Close)
	return Config{OsakaFrameExecutor: func(code, input []byte, gas uint64) ([]byte, uint64, error) {
		output, remaining, err := engine.Run(code, input, gas)
		switch {
		case errors.Is(err, guillotinebench.ErrOutOfGas):
			err = ErrOutOfGas
		case errors.Is(err, guillotinebench.ErrRevert):
			err = ErrExecutionReverted
		}
		return output, remaining, err
	}}
}

func newGuillotineFrameExample(tb testing.TB, fixture guillotineFixture, backend string) func() ([]byte, uint64, error) {
	block := evmtypes.BlockContext{BlockNumber: 1, Time: 1, PrevRanDao: &common.Hash{}}
	evm := NewEVM(block, evmtypes.TxContext{}, state.New(state.NewNoopReader()),
		chain.TestChainOsakaConfig, guillotineConfig(tb, fixture.code, backend))
	if !evm.chainRules.IsOsaka || evm.chainRules.IsAmsterdam {
		tb.Fatal("invalid fork configuration")
	}
	gas := mdgas.MdGas{Execution: fixture.gas}
	contract := NewContract(accounts.ZeroAddress, accounts.ZeroAddress, accounts.ZeroAddress, uint256.Int{})
	contract.Code = fixture.code
	contract.CodeHash = accounts.InternCodeHash(crypto.Keccak256Hash(fixture.code))
	return func() ([]byte, uint64, error) {
		output, remaining, _, err := evm.Run(*contract, gas, fixture.input, false)
		if err != nil && !errors.Is(err, ErrExecutionReverted) {
			return output, fixture.gas, err
		}
		return output, fixture.gas - remaining.Execution, err
	}
}
