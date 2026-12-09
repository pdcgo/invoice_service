package invoice_service

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/pdcgo/event_source"
	"github.com/pdcgo/invoice_service/invoice_models"
	"github.com/pdcgo/invoice_service/invoice_v2"
	"github.com/pdcgo/san_collection/san_config"
	invoice_iface "github.com/pdcgo/schema/services/invoice_iface/v2"
	"github.com/pdcgo/schema/services/selling_iface/v1"
	"github.com/pdcgo/schema/services/warehouse_iface/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type InvoicePushHandler event_source.PushHandler

// NewInvoicePushHandler decodes pushed events and posts their balance entries, exactly
// once. A message-id inbox row (Pub/Sub MessageID + subscription) is written inside the
// same transaction as the balance work: if it already exists the message was applied
// before and we skip; if the work fails the whole transaction (inbox row included) rolls
// back so a redelivery reprocesses it. This guards against Pub/Sub redelivery
// double-posting balances. Mirrors inventory_service.NewInventoryPushHandler.
func NewInvoicePushHandler(
	db *gorm.DB,
	projectCfg *san_config.ProjectConfig,
) InvoicePushHandler {

	return func(ctx context.Context, msg *event_source.PushRequest) error {
		return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			seen := invoice_models.InvoiceExactlyOnceLog{
				ID:           msg.Message.MessageID,
				Subscription: msg.Subscription,
				CreatedAt:    time.Now(),
			}
			res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&seen)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return nil // already processed
			}

			switch msg.Subscription {
			case projectCfg.PubsubSubscriberPath("invoice-selling-sub"):
				var event selling_iface.SellingEvent
				if err := protojson.Unmarshal(msg.Message.Data, &event); err != nil {
					return err
				}

				switch data := event.Data.(type) {
				case *selling_iface.SellingEvent_OrderCreated:
					oc := data.OrderCreated
					return postOrderBalances(tx, oc.OrderId, false, oc.TransactionTime.AsTime())
				case *selling_iface.SellingEvent_OrderCanceled:
					oc := data.OrderCanceled
					return postOrderBalances(tx, oc.OrderId, true, oc.TransactionTime.AsTime())

				case *selling_iface.SellingEvent_PaymentAccept:
					pa := data.PaymentAccept
					return postPaymentAcceptBalance(tx, pa.SubmissionId, time.Now())
				}
			case projectCfg.PubsubSubscriberPath("invoice-stock-sub"):
				var event warehouse_iface.StockEvent
				if err := protojson.Unmarshal(msg.Message.Data, &event); err != nil {
					return err
				}

				switch data := event.Data.(type) {
				case *warehouse_iface.StockEvent_RestockAccepted:
					ra := data.RestockAccepted
					return postCodFeeBalance(tx, float64(ra.TransactionId), time.Now())
				case *warehouse_iface.StockEvent_ReturnAccepted:
					ra := data.ReturnAccepted
					return postCodFeeBalance(tx, float64(ra.TransactionId), time.Now())
				case *warehouse_iface.StockEvent_StockProblem:
					sp := data.StockProblem
					return postProblemStockBalance(tx, sp.TransactionId, time.Now())
				case *warehouse_iface.StockEvent_StockFoundBack:
					fb := data.StockFoundBack
					return postFoundBackBalance(tx, fb.TransactionId, time.Now())
				}

			}

			return nil
		})
	}
}

type ProblemStock struct {
	TeamID      uint64
	Amount      float64
	ForTeamID   uint64
	TxItemID    uint64
	ProductName string
}

// postProblemStockBalance posts a STOCK_PROBLEM double entry for each warehouse-side
// lost/broken item of a transaction: the warehouse (team_id) owes the product team
// (for_team_id) the value of the lost/broken stock. Recovery of that stock is credited
// back by postFoundBackBalance on StockFoundBack.
func postProblemStockBalance(tx *gorm.DB, transactionId uint64, now time.Time) error {
	items, err := getProblemStock(tx, transactionId)
	if err != nil {
		return err
	}
	for _, item := range items {
		// skip degenerate rows so a bad row isn't a poison message.
		if item.TeamID == 0 || item.ForTeamID == 0 || item.TeamID == item.ForTeamID || item.Amount <= 0 {
			continue
		}
		note := fmt.Sprintf("stock problem tx %d %s", transactionId, item.ProductName)
		// The warehouse (team_id) owes the product team (for_team_id): a RECEIVABLE on
		// the product-team side mirrors to a PAYABLE on the warehouse side.
		if err := invoice_v2.PostBalanceLog(
			tx, item.ForTeamID, item.TeamID,
			invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_STOCK_PROBLEM,
			item.Amount, invoice_iface.BalanceType_BALANCE_TYPE_RECEIVABLE,
			note, 0, now,
			&invoice_v2.BrokenSource{
				TxID:        transactionId,
				TxItemID:    item.TxItemID,
				TeamID:      item.ForTeamID, // product-owning team, the party that is owed
				WarehouseID: item.TeamID,
			},
		); err != nil {
			return err
		}
	}
	return nil
}

// getProblemStock returns the warehouse-side problem items (lost/broken at the
// warehouse) of an inv transaction: the warehouse that holds the stock (team_id),
// the problem value (amount), the product-owning team (for_team_id) and product name.
//
// The amount is the problem's own quantity priced at the line's unit price
// (iip.count * iti.price), not the whole line total: a line may carry more units than
// went missing, and recovery (StockFoundBack) credits back per unit, so charging the
// line total would leave the pair permanently in debt after a full recovery.
func getProblemStock(tx *gorm.DB, transactionId uint64) ([]*ProblemStock, error) {
	items := []*ProblemStock{}
	err := tx.
		Table("inv_item_problems iip").
		Joins("left join inv_transactions it on iip.tx_id = it.id").
		Joins("left join inv_tx_items iti on iti.id = iip.tx_item_id").
		Joins("left join skus s on s.id = iti.sku_id").
		Joins("left join products p on p.id = s.product_id").
		Where("iip.problem_type IN ?", []string{"lost_w", "broken_w"}).
		Where("iip.tx_id = ?", transactionId).
		Select([]string{
			"it.warehouse_id as team_id",
			"iip.count * iti.price as amount",
			"s.team_id as for_team_id",
			"iip.tx_item_id",
			"p.name as product_name",
		}).
		Find(&items).
		Error
	if err != nil {
		return nil, err
	}
	return items, nil
}

type FoundBackStock struct {
	TeamID      uint64
	Amount      float64
	ForTeamID   uint64
	TxItemID    uint64 // the recovery's own inbound line, not the problem's
	ProductName string
}

// postFoundBackBalance credits back the STOCK_PROBLEM debt for stock that turned up
// again. The event carries the *inbound* transaction the legacy resolution creates for
// the recovery, whose items already hold count * the original problem price — exactly the
// value to give back to the warehouse (team_id), mirroring postProblemStockBalance.
//
// The credit is drawn from the debt the resolved problem transactions actually created
// (see foundBackBudget), so it can neither erase another transaction's debt nor exceed
// what was charged — the legacy resolution also recovers `disaster` and `sample`
// problems, which are never charged here.
func postFoundBackBalance(tx *gorm.DB, transactionId uint64, now time.Time) error {
	items, err := getFoundBackStock(tx, transactionId)
	if err != nil {
		return err
	}
	problemTxIDs, err := getFoundBackProblemTx(tx, transactionId)
	if err != nil {
		return err
	}

	// Creditable debt per (product team, warehouse) pair; resolved on first use, then
	// drawn down so several recovered items of one transaction share one budget.
	budgets := map[[2]uint64]*foundBackBudget{}
	for _, item := range items {
		// skip degenerate rows so a bad row isn't a poison message.
		if item.TeamID == 0 || item.ForTeamID == 0 || item.TeamID == item.ForTeamID || item.Amount <= 0 {
			continue
		}

		pair := [2]uint64{item.ForTeamID, item.TeamID}
		budget := budgets[pair]
		if budget == nil {
			budget, err = newFoundBackBudget(tx, item.ForTeamID, item.TeamID, problemTxIDs)
			if err != nil {
				return err
			}
			budgets[pair] = budget
		}

		note := fmt.Sprintf("found back tx %d %s", transactionId, item.ProductName)
		for _, credit := range budget.draw(item.Amount) {
			// The credit points back at the PROBLEM transaction, not at this recovery, so
			// a problem's charge and its credit join together and net out.
			var src []invoice_v2.LedgerSource
			if credit.problemTxID != 0 {
				src = append(src, &invoice_v2.FoundBackSource{
					ProblemTxID:      credit.problemTxID,
					RecoveryTxID:     transactionId,
					RecoveryTxItemID: item.TxItemID,
					TeamID:           item.ForTeamID,
					WarehouseID:      item.TeamID,
				})
			}
			// Mirror of the problem post: the warehouse (team_id) settles what it owed the
			// product team (for_team_id), so the legs swap and the balance type flips.
			err = invoice_v2.PostBalanceLog(
				tx, item.TeamID, item.ForTeamID,
				invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_STOCK_FOUND_BACK,
				credit.amount, invoice_iface.BalanceType_BALANCE_TYPE_PAYABLE,
				note, 0, now,
				src...,
			)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// foundBackCredit is one slice of a recovery's credit, charged back against the problem
// transaction whose debt it settles.
type foundBackCredit struct {
	problemTxID uint64
	amount      float64
}

// foundBackBudget is how much stock-problem debt a (product team, warehouse) pair may
// still give back, bucketed by the problem transaction that charged it.
type foundBackBudget struct {
	txIDs      []uint64           // problem transactions with debt left, in resolution order
	byTx       map[uint64]float64 // outstanding attributed debt per problem transaction
	unattached float64            // pair-wide fallback, see newFoundBackBudget
	fallbackTx uint64
}

// newFoundBackBudget resolves what the pair may still be credited. It prefers debt
// attributed to the problem transactions this recovery resolves; when none of them has
// attributed debt left it falls back to the pair's whole stock-problem balance, because
// legs posted before source rows existed carry no attribution and would otherwise make
// an old problem's recovery credit nothing at all.
func newFoundBackBudget(
	tx *gorm.DB,
	productTeamID, warehouseID uint64,
	problemTxIDs []uint64,
) (*foundBackBudget, error) {
	budget := &foundBackBudget{byTx: map[uint64]float64{}}

	if len(problemTxIDs) > 0 {
		budget.fallbackTx = problemTxIDs[0]
		attributed, err := attributedProblemExposure(tx, productTeamID, warehouseID, problemTxIDs)
		if err != nil {
			return nil, err
		}
		for _, txID := range problemTxIDs {
			if attributed[txID] > 0 {
				budget.txIDs = append(budget.txIDs, txID)
				budget.byTx[txID] = attributed[txID]
			}
		}
	}
	if len(budget.txIDs) > 0 {
		return budget, nil
	}

	pairExposure, err := stockProblemExposure(tx, productTeamID, warehouseID)
	if err != nil {
		return nil, err
	}
	budget.unattached = pairExposure
	return budget, nil
}

// draw takes up to amount out of the budget, returning the slices it came from — nothing
// once the budget is exhausted, which is what caps a recovery to what was charged.
func (b *foundBackBudget) draw(amount float64) []foundBackCredit {
	credits := []foundBackCredit{}
	for _, txID := range b.txIDs {
		if amount <= 0 {
			break
		}
		left := b.byTx[txID]
		if left <= 0 {
			continue
		}
		take := amount
		if take > left {
			take = left
		}
		b.byTx[txID] = left - take
		amount -= take
		credits = append(credits, foundBackCredit{problemTxID: txID, amount: take})
	}
	if amount > 0 && b.unattached > 0 {
		take := amount
		if take > b.unattached {
			take = b.unattached
		}
		b.unattached -= take
		credits = append(credits, foundBackCredit{problemTxID: b.fallbackTx, amount: take})
	}
	return credits
}

// getFoundBackProblemTx returns the problem transactions a recovery resolves. The legacy
// resolution links them to the inbound transaction it creates (inv_resolutions.in_tx_id),
// which is the id the StockFoundBack event carries.
func getFoundBackProblemTx(tx *gorm.DB, foundBackTxID uint64) ([]uint64, error) {
	ids := []uint64{}
	err := tx.
		Table("inv_resolutions").
		Where("in_tx_id = ?", foundBackTxID).
		Where("inv_resolution_type = ?", "founded").
		Order("tx_id ASC").
		Pluck("tx_id", &ids).
		Error
	if err != nil {
		return nil, err
	}
	return ids, nil
}

type problemTxExposure struct {
	TxID     uint64
	Exposure float64
}

// attributedProblemExposure returns, per problem transaction, the stock-problem debt the
// warehouse still owes the product team — each transaction's charges netted against the
// found-back credits already given for it.
//
// Charges and credits live in different source tables and carry different change types,
// so both arms are required: reading only the charge side would leave exposure permanently
// at its original value and let the same stock be credited back more than once.
func attributedProblemExposure(
	tx *gorm.DB,
	productTeamID, warehouseID uint64,
	problemTxIDs []uint64,
) (map[uint64]float64, error) {
	const query = `
SELECT tx_id, COALESCE(SUM(amount), 0) AS exposure
FROM (
    SELECT s.tx_id AS tx_id, l.change_amount AS amount
    FROM balance_change_logs l
    JOIN balance_change_broken_sources s ON s.balance_change_log_id = l.id
    WHERE l.team_id = ? AND l.for_team_id = ?
      AND l.balance_type = ? AND l.change_type = ?
      AND s.tx_id IN ?
    UNION ALL
    SELECT f.problem_tx_id AS tx_id, l.change_amount AS amount
    FROM balance_change_logs l
    JOIN balance_change_found_back_sources f ON f.balance_change_log_id = l.id
    WHERE l.team_id = ? AND l.for_team_id = ?
      AND l.balance_type = ? AND l.change_type = ?
      AND f.problem_tx_id IN ?
) legs
GROUP BY tx_id`

	receivable := invoice_iface.BalanceType_BALANCE_TYPE_RECEIVABLE
	rows := []*problemTxExposure{}
	err := tx.
		Raw(query,
			productTeamID, warehouseID,
			receivable, invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_STOCK_PROBLEM,
			problemTxIDs,
			productTeamID, warehouseID,
			receivable, invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_STOCK_FOUND_BACK,
			problemTxIDs,
		).
		Scan(&rows).
		Error
	if err != nil {
		return nil, err
	}

	exposure := map[uint64]float64{}
	for _, row := range rows {
		exposure[row.TxID] = row.Exposure
	}
	return exposure, nil
}

// getFoundBackStock returns the recovered items of a found-back inbound transaction: the
// warehouse that holds the stock (team_id), the recovered value (amount, stored as
// count * price by the legacy inbound writer), the product-owning team (for_team_id) and
// the product name. Shapes its result like getProblemStock so both post the same way.
func getFoundBackStock(tx *gorm.DB, transactionId uint64) ([]*FoundBackStock, error) {
	items := []*FoundBackStock{}
	err := tx.
		Table("inv_tx_items iti").
		Joins("left join inv_transactions it on it.id = iti.inv_transaction_id").
		Joins("left join skus s on s.id = iti.sku_id").
		Joins("left join products p on p.id = s.product_id").
		Where("iti.inv_transaction_id = ?", transactionId).
		Select([]string{
			"it.warehouse_id as team_id",
			"iti.total as amount",
			"s.team_id as for_team_id",
			"iti.id as tx_item_id",
			"p.name as product_name",
		}).
		Find(&items).
		Error
	if err != nil {
		return nil, err
	}
	return items, nil
}

// stockProblemExposure returns how much stock-problem debt the warehouse still owes the
// product team: the net of every STOCK_PROBLEM charge and STOCK_FOUND_BACK credit posted
// on their RECEIVABLE account. Zero means nothing left to give back.
//
// Both change types are required — counting only charges would never let this fall.
func stockProblemExposure(tx *gorm.DB, productTeamID, warehouseID uint64) (float64, error) {
	var exposure float64
	err := tx.
		Model(&invoice_models.BalanceChangeLog{}).
		Where("team_id = ?", productTeamID).
		Where("for_team_id = ?", warehouseID).
		Where("balance_type = ?", invoice_iface.BalanceType_BALANCE_TYPE_RECEIVABLE).
		Where("change_type IN ?", []invoice_iface.BalanceChangeType{
			invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_STOCK_PROBLEM,
			invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_STOCK_FOUND_BACK,
		}).
		Select("COALESCE(SUM(change_amount), 0)").
		Scan(&exposure).
		Error
	if err != nil {
		return 0, err
	}
	return exposure, nil
}

type CodFee struct {
	CodFee    float64
	TeamID    uint64
	ForTeamID uint64
}

// postCodFeeBalance posts the COD_FEE double entry for an accepted restock: the
// transaction's team (team_id) owes the warehouse team (for_team_id = warehouse_id)
// the COD fee. It is forward-only — restock acceptances aren't reversed here.
func postCodFeeBalance(tx *gorm.DB, transactionId float64, now time.Time) error {
	info, err := getCodFee(tx, transactionId)
	if err != nil {
		return err
	}
	// skip degenerate rows (no fee, no warehouse, self-pair) so a bad row isn't a poison message.
	if info.TeamID == 0 || info.ForTeamID == 0 || info.TeamID == info.ForTeamID || info.CodFee <= 0 {
		return nil
	}
	note := fmt.Sprintf("restock %d cod fee", uint64(transactionId))
	// The warehouse (for_team_id) is owed by the team (team_id): a RECEIVABLE on the
	// warehouse side mirrors to a PAYABLE on the team side.
	return invoice_v2.PostBalanceLog(
		tx, info.ForTeamID, info.TeamID,
		invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_COD_FEE,
		info.CodFee, invoice_iface.BalanceType_BALANCE_TYPE_RECEIVABLE,
		note, 0, now,
		&invoice_v2.RestockSource{
			TxID:        uint64(transactionId),
			TeamID:      info.TeamID, // the team charged the fee, constant across legs
			WarehouseID: info.ForTeamID,
		},
	)
}

// getCodFee returns the COD fee charged on an inv transaction together with the
// team that pays it (the transaction's team) and the warehouse team that charges
// it (warehouse_id, used as a team id). Zero values (e.g. no restock cost row)
// signal "nothing to post".
func getCodFee(tx *gorm.DB, transactionId float64) (*CodFee, error) {
	info := CodFee{}
	err := tx.
		Table("inv_transactions it").
		Joins("left join restock_costs rc on rc.inv_transaction_id = it.id").
		Where("it.id = ?", transactionId).
		Select([]string{
			"rc.cod_fee",
			"it.warehouse_id as for_team_id",
			"it.team_id",
		}).
		Find(&info).
		Error
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// postOrderBalances posts (or reverses, when reverse=true) every balance entry an
// order produces — the cross-team product fees and the warehouse fee — within the
// caller's transaction so they commit or roll back together.
func postOrderBalances(tx *gorm.DB, orderID uint64, reverse bool, now time.Time) error {
	if err := postCrossOrderBalance(tx, orderID, reverse, now); err != nil {
		return err
	}
	return postWarehouseFeeBalance(tx, orderID, reverse, now)
}

// postCrossOrderBalance posts (or reverses) the PRODUCT_FEE double entry for an
// order's cross items: order team A owes product team B for the cross-sold line.
// reverse=true undoes it (swaps the pair and the balance type), so create+cancel
// for the same order nets to zero.
func postCrossOrderBalance(tx *gorm.DB, orderID uint64, reverse bool, now time.Time) error {
	items, err := getProductCrossItem(tx, orderID)
	if err != nil {
		return err
	}
	for _, item := range items {
		// skip degenerate rows (e.g. null product->team join) so a bad row isn't a poison message.
		if item.TeamID == 0 || item.ProductTeamID == 0 || item.TeamID == item.ProductTeamID || item.Total <= 0 {
			continue
		}
		team, forTeam := item.ProductTeamID, item.TeamID // B owed by A
		bt := invoice_iface.BalanceType_BALANCE_TYPE_RECEIVABLE
		verb := ""
		if reverse {
			team, forTeam = item.TeamID, item.ProductTeamID
			bt = invoice_iface.BalanceType_BALANCE_TYPE_PAYABLE
			verb = "cancel "
		}
		note := fmt.Sprintf("%sorder %s cross product %s", verb, item.OrderExternalID, item.ProductName)
		if err := invoice_v2.PostBalanceLog(
			tx, team, forTeam,
			invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_PRODUCT_FEE,
			item.Total, bt, note, item.CreatedByID, now,
			&invoice_v2.OrderSource{
				OrderSystem: invoice_iface.OrderSystem_ORDER_SYSTEM_LEGACY,
				OrderID:     orderID,
				OrderItemID: item.OrderItemID, // the cross line this fee is charged for
				TeamID:      item.TeamID,      // ordering team, constant on create + reverse
				WarehouseID: item.WarehouseID,
			},
		); err != nil {
			return err
		}
	}
	return nil
}

type InvoicePushHttpHandler http.HandlerFunc

func NewInvoicePushHttpHandler(handler InvoicePushHandler) InvoicePushHttpHandler {
	return InvoicePushHttpHandler(event_source.NewMuxPushhandler(event_source.PushHandler(handler)))
}

type ProductCrossItem struct {
	TeamID          uint64
	ProductTeamID   uint64
	WarehouseID     uint64
	CreatedByID     uint64
	OrderItemID     uint64
	OrderExternalID string
	ProductName     string
	Count           int
	Total           float64
}

// getProductCrossItem returns the cross-team items of an order (items not owned
// by the ordering team), with the ordering team, the product-owning team, and
// the line totals.
func getProductCrossItem(tx *gorm.DB, orderID uint64) ([]*ProductCrossItem, error) {
	items := []*ProductCrossItem{}
	err := tx.
		Table("order_items oi").
		Joins("left join orders o on o.id = oi.order_id").
		Joins("left join products p on p.id = oi.product_id").
		Joins("left join inv_transactions it on it.id = o.invertory_tx_id").
		Where("oi.owned != ?", true).
		Where("oi.order_id = ?", orderID).
		Select([]string{
			"o.team_id",
			"o.order_ref_id as order_external_id",
			"p.team_id as product_team_id",
			"it.warehouse_id",
			"oi.id as order_item_id",
			"oi.count",
			"oi.total",
			"oi.product_name",
			"o.created_by_id",
		}).
		Find(&items).
		Error
	if err != nil {
		return nil, err
	}
	return items, nil
}

// postWarehouseFeeBalance posts (or reverses) the WAREHOUSE_FEE double entry for
// an order: the ordering team A owes the warehouse team B the order's warehouse
// fee. reverse=true undoes it (swaps the pair and the balance type), so
// create+cancel for the same order nets to zero.
func postWarehouseFeeBalance(tx *gorm.DB, orderID uint64, reverse bool, now time.Time) error {
	info, err := getWarehouseFee(tx, orderID)
	if err != nil {
		return err
	}
	// skip degenerate rows (no warehouse, zero fee, etc.) so a bad row isn't a poison message.
	if info.TeamID == 0 || info.WarehouseID == 0 || info.TeamID == info.WarehouseID || info.Fee <= 0 {
		return nil
	}
	team, forTeam := info.WarehouseID, info.TeamID // B owed by A
	bt := invoice_iface.BalanceType_BALANCE_TYPE_RECEIVABLE
	verb := ""
	if reverse {
		team, forTeam = info.TeamID, info.WarehouseID
		bt = invoice_iface.BalanceType_BALANCE_TYPE_PAYABLE
		verb = "cancel "
	}
	note := fmt.Sprintf("%sorder %s warehouse fee", verb, info.OrderExternalID)
	return invoice_v2.PostBalanceLog(
		tx, team, forTeam,
		invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_WAREHOUSE_FEE,
		info.Fee, bt, note, info.CreatedByID, now,
		&invoice_v2.OrderSource{
			OrderSystem: invoice_iface.OrderSystem_ORDER_SYSTEM_LEGACY,
			OrderID:     orderID,
			TeamID:      info.TeamID, // ordering team, constant on create + reverse
			WarehouseID: info.WarehouseID,
		},
	)
}

type OrderWarehouseFee struct {
	TeamID          uint64
	WarehouseID     uint64
	CreatedByID     uint64
	OrderExternalID string
	Fee             float64
}

// getWarehouseFee returns the ordering team, the warehouse team that charged the
// fee (the inv transaction's warehouse_id, used as a team id), and the fee amount
// for an order. Zero values (e.g. no inv transaction) signal "nothing to post".
func getWarehouseFee(tx *gorm.DB, orderID uint64) (*OrderWarehouseFee, error) {
	info := OrderWarehouseFee{}
	err := tx.
		Table("orders o").
		Joins("left join inv_transactions it on it.id = o.invertory_tx_id").
		Where("o.id = ?", orderID).
		Select([]string{
			"o.team_id",
			"it.warehouse_id",
			"o.created_by_id",
			"o.order_ref_id as order_external_id",
			"o.warehouse_fee as fee",
		}).
		Find(&info).
		Error
	if err != nil {
		return nil, err
	}
	return &info, nil
}

type PaymentAcceptInfo struct {
	TeamID    uint64 // payer (invoices.from_team_id, the debtor)
	ForTeamID uint64 // receiver (invoices.to_team_id, the creditor)
	Amount    float64
}

// postPaymentAcceptBalance settles an accepted payment submission in the v2 ledger: the
// payer (from_team) pays the receiver (to_team) the submitted amount, moving the payer's
// PAYABLE toward zero (mirrored on the receiver's RECEIVABLE). Forward-only.
func postPaymentAcceptBalance(tx *gorm.DB, submissionID uint64, now time.Time) error {
	info, err := getPaymentSubmission(tx, submissionID)
	if err != nil {
		return err
	}
	// skip degenerate rows (no teams, self-pair, no amount) so a bad row isn't a poison message.
	if info.TeamID == 0 || info.ForTeamID == 0 || info.TeamID == info.ForTeamID || info.Amount <= 0 {
		return nil
	}
	note := fmt.Sprintf("payment submission #%d", submissionID)
	// The payer (from_team) settles its PAYABLE to the receiver (to_team): a PAYMENT change
	// moves the payer's PAYABLE toward zero (mirrored on the receiver's RECEIVABLE).
	return invoice_v2.PostBalanceLog(
		tx, info.TeamID, info.ForTeamID,
		invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_PAYMENT,
		info.Amount, invoice_iface.BalanceType_BALANCE_TYPE_PAYABLE,
		note, 0, now,
	)
}

// getPaymentSubmission returns the payer team, receiver team and amount of a payment
// submission, derived from any of its linked invoices (which all share the same from/to
// pair) and the submission's amount. Zero values (e.g. submission not found) signal
// "nothing to post". Mirrors the invoices<->invoice_payment_submission join that
// invoice_mutations.AcceptSubmission uses.
func getPaymentSubmission(tx *gorm.DB, submissionID uint64) (*PaymentAcceptInfo, error) {
	info := PaymentAcceptInfo{}
	err := tx.
		Table("payment_submissions ps").
		Joins("left join invoice_payment_submission ips on ips.payment_submission_id = ps.id").
		Joins("left join invoices i on i.id = ips.invoice_id").
		Where("ps.id = ?", submissionID).
		Select([]string{
			"i.from_team_id as team_id",
			"i.to_team_id as for_team_id",
			"ps.amount",
		}).
		Limit(1).
		Find(&info).
		Error
	if err != nil {
		return nil, err
	}
	return &info, nil
}
