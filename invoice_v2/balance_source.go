package invoice_v2

import (
	"time"

	"github.com/pdcgo/invoice_service/invoice_models"
	invoice_iface "github.com/pdcgo/schema/services/invoice_iface/v2"
	"gorm.io/gorm"
)

// LedgerSource attributes a posted ledger leg to whatever caused it. Each source knows
// how to record itself, so a new cause is a new type here rather than another parameter
// threaded through PostBalanceLog.
//
// One row per ledger LEG (the source tables key on balance_change_log_id), and both legs
// of a post — plus both legs of whatever reverses it later — carry the SAME key, so an
// entry and its reversal join together and net to zero.
//
// attach is unexported on purpose: other modules pass these values in, but only this
// package decides what a valid source is.
type LedgerSource interface {
	attach(tx *gorm.DB, changeLogID uint64, now time.Time) error
}

// OrderSource attributes the posted ledger legs to the order that caused them
// (order-driven fees). When passed, both the primary and mirror legs get a
// BalanceChangeOrderSource row keyed by their balance_change_log id. OrderSystem
// disambiguates the legacy vs v3 order id-space. TeamID is the canonical ordering
// team (constant across legs and create/cancel), not the leg's own team.
//
// OrderItemID is 0 when the fee is not attributable to one line — the order-level
// warehouse fee, and the v3 product fee, which is already summed per owning team
// across that team's items.
type OrderSource struct {
	OrderSystem invoice_iface.OrderSystem
	OrderID     uint64
	OrderItemID uint64
	TeamID      uint64
	WarehouseID uint64
}

func (s *OrderSource) attach(tx *gorm.DB, changeLogID uint64, now time.Time) error {
	source := invoice_models.BalanceChangeOrderSource{
		BalanceChangeLogID: changeLogID,
		OrderSystem:        s.OrderSystem,
		OrderID:            s.OrderID,
		OrderItemID:        s.OrderItemID,
		TeamID:             s.TeamID,
		WarehouseID:        s.WarehouseID,
		CreatedAt:          now,
	}
	return tx.Create(&source).Error
}

// RestockSource attributes the posted legs to the inventory transaction that carried the
// goods in: the COD fee charged when a restock is accepted, and the warehouse accept fee
// inventory_service posts in the same tx. TeamID is the team the fee is charged to,
// constant across both legs; TxItemID is 0 when the fee is transaction-level.
type RestockSource struct {
	TxID        uint64
	TxItemID    uint64
	TeamID      uint64
	WarehouseID uint64
}

func (s *RestockSource) attach(tx *gorm.DB, changeLogID uint64, now time.Time) error {
	source := invoice_models.BalanceChangeRestockSource{
		BalanceChangeLogID: changeLogID,
		TxID:               s.TxID,
		TxItemID:           s.TxItemID,
		TeamID:             s.TeamID,
		WarehouseID:        s.WarehouseID,
		CreatedAt:          now,
	}
	return tx.Create(&source).Error
}

// BrokenSource attributes the posted legs to the inventory transaction whose stock went
// missing (the stock_problem charge). TxID is that PROBLEM transaction and TxItemID the
// line that went missing.
//
// TeamID is the product-owning team that is owed, constant across both legs.
//
// The credit given back later is not a BrokenSource — see FoundBackSource.
type BrokenSource struct {
	TxID        uint64
	TxItemID    uint64
	TeamID      uint64
	WarehouseID uint64
}

func (s *BrokenSource) attach(tx *gorm.DB, changeLogID uint64, now time.Time) error {
	source := invoice_models.BalanceChangeBrokenSource{
		BalanceChangeLogID: changeLogID,
		TxID:               s.TxID,
		TxItemID:           s.TxItemID,
		TeamID:             s.TeamID,
		WarehouseID:        s.WarehouseID,
		CreatedAt:          now,
	}
	return tx.Create(&source).Error
}

// FoundBackSource attributes the posted legs to stock that turned up again.
//
// ProblemTxID is the PROBLEM transaction whose debt this credit settles — the same id
// the matching BrokenSource carries, so a charge and its recovery join on it, and so
// outstanding exposure can be netted across both tables. A credit that lost this id
// could never be counted off the debt.
//
// RecoveryTxID / RecoveryTxItemID are the adjustment-in transaction and line the legacy
// resolution created for the recovery. TeamID is the product-owning team, constant
// across both legs, matching the BrokenSource contract.
type FoundBackSource struct {
	ProblemTxID      uint64
	RecoveryTxID     uint64
	RecoveryTxItemID uint64
	TeamID           uint64
	WarehouseID      uint64
}

func (s *FoundBackSource) attach(tx *gorm.DB, changeLogID uint64, now time.Time) error {
	source := invoice_models.BalanceChangeFoundBackSource{
		BalanceChangeLogID: changeLogID,
		ProblemTxID:        s.ProblemTxID,
		RecoveryTxID:       s.RecoveryTxID,
		RecoveryTxItemID:   s.RecoveryTxItemID,
		TeamID:             s.TeamID,
		WarehouseID:        s.WarehouseID,
		CreatedAt:          now,
	}
	return tx.Create(&source).Error
}
