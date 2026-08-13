package invoice_service_test

import (
	"testing"
	"time"

	"github.com/pdcgo/event_source/event_source_mock"
	"github.com/pdcgo/invoice_service"
	"github.com/pdcgo/invoice_service/invoice_models"
	"github.com/pdcgo/san_collection/san_config"
	invoice_iface "github.com/pdcgo/schema/services/invoice_iface/v2"
	"github.com/pdcgo/schema/services/selling_iface/v1"
	"github.com/pdcgo/schema/services/warehouse_iface/v1"
	"github.com/pdcgo/shared/db_models"
	"github.com/pdcgo/shared/pkg/moretest"
	"github.com/pdcgo/shared/pkg/moretest/moretest_mock"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/gorm"
)

const (
	receivable     = invoice_iface.BalanceType_BALANCE_TYPE_RECEIVABLE
	payable        = invoice_iface.BalanceType_BALANCE_TYPE_PAYABLE
	productFee     = invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_PRODUCT_FEE
	warehouseFee   = invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_WAREHOUSE_FEE
	codFee         = invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_COD_FEE
	stockProblem   = invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_STOCK_PROBLEM
	stockFoundBack = invoice_iface.BalanceChangeType_BALANCE_CHANGE_TYPE_STOCK_FOUND_BACK
)

// testInvItemProblem maps to the legacy `inv_item_problems` table (no shared
// db_models exist for it) so the test can migrate/seed it without importing the
// warehouse_service_legacy module.
type testInvItemProblem struct {
	ID          uint `gorm:"primarykey"`
	SkuID       string
	TxID        uint
	TxItemID    uint
	ProblemType string
	Count       int
}

func (testInvItemProblem) TableName() string { return "inv_item_problems" }

// testInvResolution maps to the legacy `inv_resolutions` table (same reason as
// testInvItemProblem) so the test can seed the link a recovery leaves behind: the inbound
// transaction it creates (in_tx_id) back to the problem transaction it resolves (tx_id).
type testInvResolution struct {
	ID                uint `gorm:"primarykey"`
	TxID              uint
	InTxID            uint
	InvResolutionType string
}

func (testInvResolution) TableName() string { return "inv_resolutions" }

func TestInvoicePushHandler(t *testing.T) {
	var scenario moretest_mock.DbScenario

	moretest.Suite(t, "invoice push handler",
		moretest.SetupListFunc{
			moretest_mock.MockPostgresDatabase(&scenario),
		},
		func(t *testing.T) {
			scenario(t, func(db *gorm.DB) {
				assert.NoError(t, db.AutoMigrate(
					&db_models.Order{},
					&db_models.OrderItem{},
					&db_models.Product{},
					&db_models.InvTransaction{},
					&invoice_models.TeamBalance{},
					&invoice_models.BalanceChangeLog{},
					&invoice_models.TeamBalanceDailyLog{},
					&invoice_models.BalanceChangeOrderSource{},
					&invoice_models.InvoiceExactlyOnceLog{},
				))

				// order team 1 sells products owned by team 2 (cross items), plus one owned item.
				products := []*db_models.Product{
					{ID: 1, TeamID: 2},
					{ID: 2, TeamID: 2},
					{ID: 3, TeamID: 1},
				}
				assert.NoError(t, db.Create(&products).Error)

				// inv transaction supplies the warehouse team (warehouse_id 9) that
				// charges the order's warehouse fee.
				invTx := &db_models.InvTransaction{ID: 10, TeamID: 1, WarehouseID: 9}
				assert.NoError(t, db.Create(invTx).Error)
				invTxID := uint(10)

				order := &db_models.Order{
					ID:            1,
					TeamID:        1,
					OrderRefID:    "ORD-1",
					CreatedByID:   7,
					InvertoryTxID: &invTxID,
					WarehouseFee:  15,
					Items: []*db_models.OrderItem{
						{OrderID: 1, ProductID: 1, Owned: false, Total: 30, Count: 1, ProductName: "A"},
						{OrderID: 1, ProductID: 2, Owned: false, Total: 20, Count: 1, ProductName: "B"},
						{OrderID: 1, ProductID: 3, Owned: true, Total: 99, Count: 1, ProductName: "C"},
					},
				}
				assert.NoError(t, db.Create(order).Error)

				projectCfg := &san_config.ProjectConfig{ProjectID: "test"}
				handler := invoice_service.NewInvoicePushHandler(db, projectCfg)
				txTime := time.Date(2026, 6, 8, 10, 0, 0, 0, time.UTC)

				balanceOf := func(teamID, forTeamID uint64, bt invoice_iface.BalanceType) (invoice_models.TeamBalance, bool) {
					var b invoice_models.TeamBalance
					res := db.Where("team_id = ? AND for_team_id = ? AND balance_type = ?", teamID, forTeamID, bt).Limit(1).Find(&b)
					assert.NoError(t, res.Error)
					return b, res.RowsAffected > 0
				}
				dailyOf := func(teamID, forTeamID uint64, bt invoice_iface.BalanceType) (invoice_models.TeamBalanceDailyLog, bool) {
					var d invoice_models.TeamBalanceDailyLog
					res := db.Where("team_id = ? AND for_team_id = ? AND balance_type = ?", teamID, forTeamID, bt).Limit(1).Find(&d)
					assert.NoError(t, res.Error)
					return d, res.RowsAffected > 0
				}
				logCount := func() int64 {
					var n int64
					assert.NoError(t, db.Model(&invoice_models.BalanceChangeLog{}).Count(&n).Error)
					return n
				}

				t.Run("order created aggregates into balance + daily log", func(t *testing.T) {
					msg := event_source_mock.NewMockEvent(t, &selling_iface.SellingEvent{
						Data: &selling_iface.SellingEvent_OrderCreated{
							OrderCreated: &selling_iface.OrderCreated{
								OrderId:         1,
								TransactionTime: timestamppb.New(txTime),
							},
						},
					})
					msg.Subscription = projectCfg.PubsubSubscriberPath("invoice-selling-sub")
					assert.NoError(t, handler(t.Context(), msg))

					// owned item (99) excluded; cross items 30+20 = 50.
					rcv, ok := balanceOf(2, 1, receivable)
					assert.True(t, ok)
					assert.Equal(t, float64(50), rcv.Balance)
					pyb, ok := balanceOf(1, 2, payable)
					assert.True(t, ok)
					assert.Equal(t, float64(-50), pyb.Balance)

					rcvDaily, ok := dailyOf(2, 1, receivable)
					assert.True(t, ok)
					assert.Equal(t, float64(0), rcvDaily.StartBalance)
					assert.Equal(t, float64(50), rcvDaily.EndBalance)
					assert.Equal(t, float64(50), rcvDaily.ChangeAmount)
					pybDaily, ok := dailyOf(1, 2, payable)
					assert.True(t, ok)
					assert.Equal(t, float64(-50), pybDaily.EndBalance)
					assert.Equal(t, float64(-50), pybDaily.ChangeAmount)

					// warehouse fee: order team 1 owes warehouse team 9 the fee (15).
					whRcv, ok := balanceOf(9, 1, receivable)
					assert.True(t, ok)
					assert.Equal(t, float64(15), whRcv.Balance)
					whPyb, ok := balanceOf(1, 9, payable)
					assert.True(t, ok)
					assert.Equal(t, float64(-15), whPyb.Balance)

					whRcvDaily, ok := dailyOf(9, 1, receivable)
					assert.True(t, ok)
					assert.Equal(t, float64(15), whRcvDaily.ChangeAmount)
					assert.Equal(t, float64(15), whRcvDaily.EndBalance)
					whPybDaily, ok := dailyOf(1, 9, payable)
					assert.True(t, ok)
					assert.Equal(t, float64(-15), whPybDaily.ChangeAmount)

					var whLog invoice_models.BalanceChangeLog
					assert.NoError(t, db.Where("team_id = ? AND for_team_id = ?", uint64(9), uint64(1)).First(&whLog).Error)
					assert.Equal(t, warehouseFee, whLog.ChangeType)
					assert.Equal(t, uint64(7), whLog.CreatedByID)

					// 2 cross items x 2 legs + 1 warehouse fee x 2 legs.
					assert.Equal(t, int64(6), logCount())
					var anyLog invoice_models.BalanceChangeLog
					assert.NoError(t, db.Where("team_id = ? AND for_team_id = ?", uint64(2), uint64(1)).First(&anyLog).Error)
					assert.Equal(t, productFee, anyLog.ChangeType)
					assert.Equal(t, uint64(7), anyLog.CreatedByID)
				})

				t.Run("order canceled reverses to zero", func(t *testing.T) {
					msg := event_source_mock.NewMockEvent(t, &selling_iface.SellingEvent{
						Data: &selling_iface.SellingEvent_OrderCanceled{
							OrderCanceled: &selling_iface.OrderCanceled{
								OrderId:         1,
								TransactionTime: timestamppb.New(txTime),
							},
						},
					})
					msg.Subscription = projectCfg.PubsubSubscriberPath("invoice-selling-sub")
					assert.NoError(t, handler(t.Context(), msg))

					rcv, _ := balanceOf(2, 1, receivable)
					assert.Equal(t, float64(0), rcv.Balance)
					pyb, _ := balanceOf(1, 2, payable)
					assert.Equal(t, float64(0), pyb.Balance)

					// same-day daily rows net out.
					rcvDaily, _ := dailyOf(2, 1, receivable)
					assert.Equal(t, float64(0), rcvDaily.ChangeAmount)
					assert.Equal(t, float64(0), rcvDaily.EndBalance)
					pybDaily, _ := dailyOf(1, 2, payable)
					assert.Equal(t, float64(0), pybDaily.ChangeAmount)
					assert.Equal(t, float64(0), pybDaily.EndBalance)

					// warehouse fee reverses to zero too.
					whRcv, _ := balanceOf(9, 1, receivable)
					assert.Equal(t, float64(0), whRcv.Balance)
					whPyb, _ := balanceOf(1, 9, payable)
					assert.Equal(t, float64(0), whPyb.Balance)

					// 6 (create) + 6 (cancel) legs.
					assert.Equal(t, int64(12), logCount())
				})
			})
		},
	)
}

func TestInvoicePushHandlerRestockCodFee(t *testing.T) {
	var scenario moretest_mock.DbScenario

	moretest.Suite(t, "invoice push handler restock cod fee",
		moretest.SetupListFunc{
			moretest_mock.MockPostgresDatabase(&scenario),
		},
		func(t *testing.T) {
			scenario(t, func(db *gorm.DB) {
				assert.NoError(t, db.AutoMigrate(
					&db_models.InvTransaction{},
					&db_models.RestockCost{},
					&invoice_models.TeamBalance{},
					&invoice_models.BalanceChangeLog{},
					&invoice_models.TeamBalanceDailyLog{},
					&invoice_models.BalanceChangeRestockSource{},
					&invoice_models.InvoiceExactlyOnceLog{},
				))

				// restock transaction 20: team 1 restocked at warehouse 9, COD fee 25.
				assert.NoError(t, db.Create(&db_models.InvTransaction{ID: 20, TeamID: 1, WarehouseID: 9}).Error)
				assert.NoError(t, db.Create(&db_models.RestockCost{InvTransactionID: 20, CodFee: 25}).Error)

				projectCfg := &san_config.ProjectConfig{ProjectID: "test"}
				handler := invoice_service.NewInvoicePushHandler(db, projectCfg)

				balanceOf := func(teamID, forTeamID uint64, bt invoice_iface.BalanceType) (invoice_models.TeamBalance, bool) {
					var b invoice_models.TeamBalance
					res := db.Where("team_id = ? AND for_team_id = ? AND balance_type = ?", teamID, forTeamID, bt).Limit(1).Find(&b)
					assert.NoError(t, res.Error)
					return b, res.RowsAffected > 0
				}

				msg := event_source_mock.NewMockEvent(t, &warehouse_iface.StockEvent{
					Data: &warehouse_iface.StockEvent_RestockAccepted{
						RestockAccepted: &warehouse_iface.RestockAccepted{TransactionId: 20},
					},
				})
				msg.Subscription = projectCfg.PubsubSubscriberPath("invoice-stock-sub")
				assert.NoError(t, handler(t.Context(), msg))

				// team 1 owes warehouse 9 the COD fee (25): warehouse receivable +25,
				// team payable -25.
				rcv, ok := balanceOf(9, 1, receivable)
				assert.True(t, ok)
				assert.Equal(t, float64(25), rcv.Balance)
				pyb, ok := balanceOf(1, 9, payable)
				assert.True(t, ok)
				assert.Equal(t, float64(-25), pyb.Balance)

				// one fee x 2 legs.
				var n int64
				assert.NoError(t, db.Model(&invoice_models.BalanceChangeLog{}).Count(&n).Error)
				assert.Equal(t, int64(2), n)

				var codLog invoice_models.BalanceChangeLog
				assert.NoError(t, db.Where("team_id = ? AND for_team_id = ?", uint64(9), uint64(1)).First(&codLog).Error)
				assert.Equal(t, codFee, codLog.ChangeType)

				// both legs are attributed to the restock transaction, with the charged
				// team as the canonical party (same on either leg).
				var codSources []invoice_models.BalanceChangeRestockSource
				assert.NoError(t, db.Order("balance_change_log_id ASC").Find(&codSources).Error)
				assert.Len(t, codSources, 2)
				for _, src := range codSources {
					assert.Equal(t, uint64(20), src.TxID)
					assert.Equal(t, uint64(1), src.TeamID)
					assert.Equal(t, uint64(9), src.WarehouseID)
				}

				t.Run("transaction without cod fee posts nothing", func(t *testing.T) {
					assert.NoError(t, db.Create(&db_models.InvTransaction{ID: 21, TeamID: 1, WarehouseID: 9}).Error)
					msg := event_source_mock.NewMockEvent(t, &warehouse_iface.StockEvent{
						Data: &warehouse_iface.StockEvent_RestockAccepted{
							RestockAccepted: &warehouse_iface.RestockAccepted{TransactionId: 21},
						},
					})
					msg.Subscription = projectCfg.PubsubSubscriberPath("invoice-stock-sub")
					assert.NoError(t, handler(t.Context(), msg))

					// balances and log count unchanged (no restock_cost row → cod_fee 0).
					rcv, _ := balanceOf(9, 1, receivable)
					assert.Equal(t, float64(25), rcv.Balance)
					var n int64
					assert.NoError(t, db.Model(&invoice_models.BalanceChangeLog{}).Count(&n).Error)
					assert.Equal(t, int64(2), n)
				})
			})
		},
	)
}

func TestInvoicePushHandlerStockProblem(t *testing.T) {
	var scenario moretest_mock.DbScenario

	moretest.Suite(t, "invoice push handler stock problem",
		moretest.SetupListFunc{
			moretest_mock.MockPostgresDatabase(&scenario),
		},
		func(t *testing.T) {
			scenario(t, func(db *gorm.DB) {
				assert.NoError(t, db.AutoMigrate(
					&db_models.InvTransaction{},
					&db_models.InvTxItem{},
					&db_models.Sku{},
					&db_models.Product{},
					&testInvItemProblem{},
					&testInvResolution{},
					&invoice_models.TeamBalance{},
					&invoice_models.BalanceChangeLog{},
					&invoice_models.TeamBalanceDailyLog{},
					&invoice_models.BalanceChangeBrokenSource{},
					&invoice_models.BalanceChangeFoundBackSource{},
					&invoice_models.InvoiceExactlyOnceLog{},
				))

				// transaction 30 at warehouse 9; product 5 owned by team 2.
				assert.NoError(t, db.Create(&db_models.InvTransaction{ID: 30, WarehouseID: 9}).Error)
				assert.NoError(t, db.Create(&db_models.Product{ID: 5, Name: "X"}).Error)
				assert.NoError(t, db.Create(&db_models.Sku{ID: "sku1", TeamID: 2, ProductID: 5}).Error)
				// line 50 holds 5 units at 20 (total 100) but only 2 went missing, so the
				// charge is the problem's own quantity (2 x 20), not the whole line total.
				assert.NoError(t, db.Create(&db_models.InvTxItem{ID: 50, SkuID: "sku1", Count: 5, Price: 20, Total: 100}).Error)
				assert.NoError(t, db.Create(&db_models.InvTxItem{ID: 51, SkuID: "sku1", Count: 3, Price: 33, Total: 99}).Error)
				// warehouse-side loss (posts) + shipping-side loss (filtered out).
				assert.NoError(t, db.Create(&testInvItemProblem{TxID: 30, TxItemID: 50, ProblemType: "lost_w", Count: 2}).Error)
				assert.NoError(t, db.Create(&testInvItemProblem{TxID: 30, TxItemID: 51, ProblemType: "lost_s", Count: 3}).Error)

				projectCfg := &san_config.ProjectConfig{ProjectID: "test"}
				handler := invoice_service.NewInvoicePushHandler(db, projectCfg)

				balanceOf := func(teamID, forTeamID uint64, bt invoice_iface.BalanceType) (invoice_models.TeamBalance, bool) {
					var b invoice_models.TeamBalance
					res := db.Where("team_id = ? AND for_team_id = ? AND balance_type = ?", teamID, forTeamID, bt).Limit(1).Find(&b)
					assert.NoError(t, res.Error)
					return b, res.RowsAffected > 0
				}

				msg := event_source_mock.NewMockEvent(t, &warehouse_iface.StockEvent{
					Data: &warehouse_iface.StockEvent_StockProblem{
						StockProblem: &warehouse_iface.StockProblem{TransactionId: 30},
					},
				})
				msg.Subscription = projectCfg.PubsubSubscriberPath("invoice-stock-sub")
				assert.NoError(t, handler(t.Context(), msg))

				// only the lost_w item (40) posts: warehouse 9 owes product team 2.
				rcv, ok := balanceOf(2, 9, receivable)
				assert.True(t, ok)
				assert.Equal(t, float64(40), rcv.Balance)
				pyb, ok := balanceOf(9, 2, payable)
				assert.True(t, ok)
				assert.Equal(t, float64(-40), pyb.Balance)

				// one warehouse-side item x 2 legs (lost_s excluded).
				var n int64
				assert.NoError(t, db.Model(&invoice_models.BalanceChangeLog{}).Count(&n).Error)
				assert.Equal(t, int64(2), n)

				var probLog invoice_models.BalanceChangeLog
				assert.NoError(t, db.Where("team_id = ? AND for_team_id = ?", uint64(2), uint64(9)).First(&probLog).Error)
				assert.Equal(t, stockProblem, probLog.ChangeType)

				// both legs are attributed to the problem transaction and its line, with
				// the product-owning team as the canonical party.
				var probSources []invoice_models.BalanceChangeBrokenSource
				assert.NoError(t, db.Order("balance_change_log_id ASC").Find(&probSources).Error)
				assert.Len(t, probSources, 2)
				for _, src := range probSources {
					assert.Equal(t, uint64(30), src.TxID)
					assert.Equal(t, uint64(50), src.TxItemID)
					assert.Equal(t, uint64(2), src.TeamID)
					assert.Equal(t, uint64(9), src.WarehouseID)
				}

				brokenSourceOf := func(logID uint64) (invoice_models.BalanceChangeBrokenSource, bool) {
					var src invoice_models.BalanceChangeBrokenSource
					res := db.Where("balance_change_log_id = ?", logID).Limit(1).Find(&src)
					assert.NoError(t, res.Error)
					return src, res.RowsAffected > 0
				}
				foundBackSourceOf := func(logID uint64) (invoice_models.BalanceChangeFoundBackSource, bool) {
					var src invoice_models.BalanceChangeFoundBackSource
					res := db.Where("balance_change_log_id = ?", logID).Limit(1).Find(&src)
					assert.NoError(t, res.Error)
					return src, res.RowsAffected > 0
				}
				logCount := func() int64 {
					var n int64
					assert.NoError(t, db.Model(&invoice_models.BalanceChangeLog{}).Count(&n).Error)
					return n
				}
				// foundBack seeds what the legacy resolution leaves behind for a recovery —
				// an inbound transaction whose items carry count * the original problem
				// price, plus the resolution row linking it to the problem transaction it
				// resolves — then pushes the matching event.
				foundBack := func(txID, itemID uint, count int, problemTxID uint) {
					assert.NoError(t, db.Create(&db_models.InvTransaction{ID: txID, TeamID: 2, WarehouseID: 9}).Error)
					assert.NoError(t, db.Create(&db_models.InvTxItem{
						ID:               itemID,
						InvTransactionID: txID,
						SkuID:            "sku1",
						Count:            count,
						Price:            20,
						Total:            float64(count) * 20,
					}).Error)
					assert.NoError(t, db.Create(&testInvResolution{
						TxID:              problemTxID,
						InTxID:            txID,
						InvResolutionType: "founded",
					}).Error)

					msg := event_source_mock.NewMockEvent(t, &warehouse_iface.StockEvent{
						Data: &warehouse_iface.StockEvent_StockFoundBack{
							StockFoundBack: &warehouse_iface.StockFoundBack{TransactionId: uint64(txID)},
						},
					})
					msg.Subscription = projectCfg.PubsubSubscriberPath("invoice-stock-sub")
					assert.NoError(t, handler(t.Context(), msg))
				}

				t.Run("found back credits the recovered units", func(t *testing.T) {
					// 1 of the 2 lost units turns up: 20 of the 40 debt is given back.
					foundBack(31, 60, 1, 30)

					rcv, _ := balanceOf(2, 9, receivable)
					assert.Equal(t, float64(20), rcv.Balance)
					pyb, _ := balanceOf(9, 2, payable)
					assert.Equal(t, float64(-20), pyb.Balance)
					assert.Equal(t, int64(4), logCount())

					var fbLog invoice_models.BalanceChangeLog
					assert.NoError(t, db.Where("team_id = ? AND for_team_id = ?", uint64(9), uint64(2)).Order("id desc").First(&fbLog).Error)
					assert.Equal(t, stockFoundBack, fbLog.ChangeType)
					assert.Equal(t, float64(20), fbLog.ChangeAmount)

					// a credit is a found-back source, not a broken one: it points back at
					// the PROBLEM transaction so charge and credit join and net out, and
					// carries the recovery's own inbound transaction and line alongside.
					_, isBroken := brokenSourceOf(fbLog.ID)
					assert.False(t, isBroken)

					src, ok := foundBackSourceOf(fbLog.ID)
					assert.True(t, ok)
					assert.Equal(t, uint64(30), src.ProblemTxID)
					assert.Equal(t, uint64(31), src.RecoveryTxID)
					assert.Equal(t, uint64(60), src.RecoveryTxItemID)
					assert.Equal(t, uint64(2), src.TeamID)
					assert.Equal(t, uint64(9), src.WarehouseID)
				})

				t.Run("found back beyond the outstanding debt is capped", func(t *testing.T) {
					// 3 units recovered (worth 60) but only 20 is still owed — the legacy
					// resolution also recovers problem types this ledger never charged.
					foundBack(32, 61, 3, 30)

					rcv, _ := balanceOf(2, 9, receivable)
					assert.Equal(t, float64(0), rcv.Balance)
					pyb, _ := balanceOf(9, 2, payable)
					assert.Equal(t, float64(0), pyb.Balance)
					assert.Equal(t, int64(6), logCount())
				})

				t.Run("found back with nothing outstanding posts nothing", func(t *testing.T) {
					foundBack(33, 62, 1, 30)

					rcv, _ := balanceOf(2, 9, receivable)
					assert.Equal(t, float64(0), rcv.Balance)
					assert.Equal(t, int64(6), logCount())
				})
			})
		},
	)
}

// TestInvoicePushHandlerFoundBackScope covers what the credit is allowed to draw from: a
// recovery settles the debt of the problem transactions it actually resolves, and only
// falls back to the pair's whole balance when those transactions carry no attribution yet
// (legs posted before source rows existed).
func TestInvoicePushHandlerFoundBackScope(t *testing.T) {
	var scenario moretest_mock.DbScenario

	moretest.Suite(t, "invoice push handler found back scope",
		moretest.SetupListFunc{
			moretest_mock.MockPostgresDatabase(&scenario),
		},
		func(t *testing.T) {
			scenario(t, func(db *gorm.DB) {
				assert.NoError(t, db.AutoMigrate(
					&db_models.InvTransaction{},
					&db_models.InvTxItem{},
					&db_models.Sku{},
					&db_models.Product{},
					&testInvItemProblem{},
					&testInvResolution{},
					&invoice_models.TeamBalance{},
					&invoice_models.BalanceChangeLog{},
					&invoice_models.TeamBalanceDailyLog{},
					&invoice_models.BalanceChangeBrokenSource{},
					&invoice_models.BalanceChangeFoundBackSource{},
					&invoice_models.InvoiceExactlyOnceLog{},
				))

				assert.NoError(t, db.Create(&db_models.Product{ID: 5, Name: "X"}).Error)
				assert.NoError(t, db.Create(&db_models.Sku{ID: "sku1", TeamID: 2, ProductID: 5}).Error)

				// two independent problems at warehouse 9 against product team 2:
				// tx 30 loses 2 units (40), tx 40 loses 1 unit (20) — 60 owed in total.
				assert.NoError(t, db.Create(&db_models.InvTransaction{ID: 30, WarehouseID: 9}).Error)
				assert.NoError(t, db.Create(&db_models.InvTransaction{ID: 40, WarehouseID: 9}).Error)
				assert.NoError(t, db.Create(&db_models.InvTxItem{ID: 50, SkuID: "sku1", Count: 5, Price: 20, Total: 100}).Error)
				assert.NoError(t, db.Create(&db_models.InvTxItem{ID: 52, SkuID: "sku1", Count: 5, Price: 20, Total: 100}).Error)
				assert.NoError(t, db.Create(&testInvItemProblem{TxID: 30, TxItemID: 50, ProblemType: "lost_w", Count: 2}).Error)
				assert.NoError(t, db.Create(&testInvItemProblem{TxID: 40, TxItemID: 52, ProblemType: "lost_w", Count: 1}).Error)

				projectCfg := &san_config.ProjectConfig{ProjectID: "test"}
				handler := invoice_service.NewInvoicePushHandler(db, projectCfg)

				balanceOf := func(teamID, forTeamID uint64, bt invoice_iface.BalanceType) invoice_models.TeamBalance {
					var b invoice_models.TeamBalance
					res := db.Where("team_id = ? AND for_team_id = ? AND balance_type = ?", teamID, forTeamID, bt).Limit(1).Find(&b)
					assert.NoError(t, res.Error)
					return b
				}
				push := func(event *warehouse_iface.StockEvent) {
					msg := event_source_mock.NewMockEvent(t, event)
					msg.Subscription = projectCfg.PubsubSubscriberPath("invoice-stock-sub")
					assert.NoError(t, handler(t.Context(), msg))
				}
				problem := func(txID uint64) {
					push(&warehouse_iface.StockEvent{
						Data: &warehouse_iface.StockEvent_StockProblem{
							StockProblem: &warehouse_iface.StockProblem{TransactionId: txID},
						},
					})
				}
				// foundBack recovers `count` units and resolves exactly one problem tx.
				foundBack := func(txID, itemID uint, count int, problemTxID uint) {
					assert.NoError(t, db.Create(&db_models.InvTransaction{ID: txID, TeamID: 2, WarehouseID: 9}).Error)
					assert.NoError(t, db.Create(&db_models.InvTxItem{
						ID:               itemID,
						InvTransactionID: txID,
						SkuID:            "sku1",
						Count:            count,
						Price:            20,
						Total:            float64(count) * 20,
					}).Error)
					assert.NoError(t, db.Create(&testInvResolution{
						TxID:              problemTxID,
						InTxID:            txID,
						InvResolutionType: "founded",
					}).Error)
					push(&warehouse_iface.StockEvent{
						Data: &warehouse_iface.StockEvent_StockFoundBack{
							StockFoundBack: &warehouse_iface.StockFoundBack{TransactionId: uint64(txID)},
						},
					})
				}

				problem(30)
				problem(40)
				assert.Equal(t, float64(60), balanceOf(2, 9, receivable).Balance)

				t.Run("credit cannot reach another transaction's debt", func(t *testing.T) {
					// 3 units recovered (worth 60) resolving ONLY tx 40, which owes 20.
					// A pair-wide cap would have wiped all 60; scoping leaves tx 30's 40.
					foundBack(41, 60, 3, 40)

					assert.Equal(t, float64(40), balanceOf(2, 9, receivable).Balance)
					assert.Equal(t, float64(-40), balanceOf(9, 2, payable).Balance)
				})

				t.Run("unattributed debt falls back to the pair balance", func(t *testing.T) {
					// simulate legs posted before attribution existed.
					assert.NoError(t, db.
						Where("tx_id = ?", uint64(30)).
						Delete(&invoice_models.BalanceChangeBrokenSource{}).
						Error)

					// 3 units recovered (worth 60) resolving tx 30, which has no
					// attribution left — the whole remaining 40 is creditable.
					foundBack(42, 61, 3, 30)

					assert.Equal(t, float64(0), balanceOf(2, 9, receivable).Balance)
					assert.Equal(t, float64(0), balanceOf(9, 2, payable).Balance)
				})
			})
		},
	)
}
