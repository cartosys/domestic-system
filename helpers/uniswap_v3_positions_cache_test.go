package helpers

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestV4PositionTransfers(t *testing.T) {
	posMgr := common.HexToAddress("0x1000000000000000000000000000000000000001")
	other := common.HexToAddress("0x2000000000000000000000000000000000000002")
	owner := common.HexToAddress("0x3000000000000000000000000000000000000003")
	sig := crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	addrTopic := func(a common.Address) common.Hash { return common.BytesToHash(a.Bytes()) }
	idTopic := func(n int64) common.Hash { return common.BigToHash(big.NewInt(n)) }

	logs := []*types.Log{
		{Address: posMgr, Topics: []common.Hash{sig, addrTopic(common.Address{}), addrTopic(owner), idTopic(7)}}, // mint
		{Address: posMgr, Topics: []common.Hash{sig, addrTopic(owner), addrTopic(common.Address{}), idTopic(5)}}, // burn
		{Address: other, Topics: []common.Hash{sig, addrTopic(common.Address{}), addrTopic(owner), idTopic(9)}},  // other contract
		{Address: posMgr, Topics: []common.Hash{sig, addrTopic(owner), addrTopic(other)}},                        // ERC-20 shape (3 topics)
		nil,
	}
	got := V4PositionTransfers(logs, posMgr)
	if len(got) != 2 {
		t.Fatalf("got %d transfers, want 2: %+v", len(got), got)
	}
	if got[0].From != (common.Address{}) || got[0].To != owner || got[0].TokenID.Int64() != 7 {
		t.Errorf("mint decoded wrong: %+v", got[0])
	}
	if got[1].From != owner || got[1].To != (common.Address{}) || got[1].TokenID.Int64() != 5 {
		t.Errorf("burn decoded wrong: %+v", got[1])
	}
}
