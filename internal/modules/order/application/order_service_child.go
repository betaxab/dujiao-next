package application

import (
	"errors"
	"strings"
	"time"

	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	couponcontract "github.com/dujiao-next/internal/modules/coupon/contract"
	coupondomain "github.com/dujiao-next/internal/modules/coupon/domain"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
)

// cancelOrderWithChildren 取消父订单并级联子订单
func (s *OrderService) cancelOrderWithChildren(order *orderdomain.Order, manualCancel bool) error {
	if order == nil {
		return ErrOrderNotFound
	}
	now := time.Now()
	err := s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
		orderStore := tx.Orders()
		productRepo := tx.Products()
		productSKURepo := tx.ProductSKUs()
		// 事务内加锁复核状态，避免与并发的支付回调竞争
		locked, err := orderStore.GetByIDForUpdate(order.ID)
		if err != nil {
			return ErrOrderFetchFailed
		}
		if locked == nil {
			return ErrOrderNotFound
		}
		// 只有未支付订单可以取消：已支付订单取消会退回钱包、释放已消耗库存，必须走退款流程
		if locked.Status != order.Status || locked.Status != constants.OrderStatusPendingPayment {
			return ErrOrderCancelNotAllowed
		}
		// 与回调同序先锁父订单。人工核实期间只允许系统关闭订单，保留原优惠券名额。
		review, err := PaymentReviewRequired(orderStore, locked.ID)
		if err != nil {
			return err
		}
		if review && manualCancel {
			return ErrOrderCancelNotAllowed
		}
		updates := map[string]interface{}{
			"canceled_at": now,
			"updated_at":  now,
		}
		if err := orderStore.UpdateStatus(order.ID, constants.OrderStatusCanceled, updates); err != nil {
			return ErrOrderUpdateFailed
		}
		for _, child := range order.Children {
			if err := orderStore.UpdateStatus(child.ID, constants.OrderStatusCanceled, updates); err != nil {
				return ErrOrderUpdateFailed
			}
		}
		secretRepo := tx.CardSecrets()
		if len(order.Children) > 0 {
			for _, child := range order.Children {
				if _, err := secretRepo.ReleaseByOrder(child.ID); err != nil {
					return err
				}
			}
		} else {
			if _, err := secretRepo.ReleaseByOrder(order.ID); err != nil {
				return err
			}
		}
		if len(order.Children) > 0 {
			for _, child := range order.Children {
				if err := releaseManualStockByItems(productRepo, productSKURepo, child.Items); err != nil {
					return err
				}
			}
		} else {
			if err := releaseManualStockByItems(productRepo, productSKURepo, order.Items); err != nil {
				return err
			}
		}

		if !review {
			couponRepo := tx.Coupons()
			usageRepo := tx.CouponUsages()
			usages, err := usageRepo.ListByOrderID(order.ID)
			if err != nil {
				return err
			}
			if len(usages) > 0 {
				if err := usageRepo.DeleteByOrderID(order.ID); err != nil {
					return err
				}
				counts := make(map[uint]int)
				for _, usage := range usages {
					counts[usage.CouponID]++
				}
				for couponID, count := range counts {
					if count <= 0 {
						continue
					}
					if err := couponRepo.DecrementUsedCount(couponID, count); err != nil {
						return err
					}
				}
			}
		}
		if s.walletService != nil {
			order.WalletPaidAmount = locked.WalletPaidAmount
			if _, err := ReleaseWalletBalance(s.walletService, tx, order, constants.WalletTxnTypeOrderRefund, "订单取消退回余额"); err != nil {
				return err
			}
		}
		orderIDs := []uint{order.ID}
		for _, child := range order.Children {
			if child.ID > 0 {
				orderIDs = append(orderIDs, child.ID)
			}
		}
		if _, err := tx.ExpirePendingPaymentsByOrderIDs(orderIDs, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	order.Status = constants.OrderStatusCanceled
	order.CanceledAt = &now
	order.UpdatedAt = now
	for i := range order.Children {
		order.Children[i].Status = constants.OrderStatusCanceled
		order.Children[i].CanceledAt = &now
		order.Children[i].UpdatedAt = now
	}
	return nil
}

// CancelOrder 用户取消订单
func (s *OrderService) CancelOrder(orderID uint, userID uint) (*orderdomain.Order, error) {
	order, err := s.orderStore.GetByIDAndUser(orderID, userID)
	if err != nil {
		return nil, ErrOrderFetchFailed
	}
	if order == nil {
		return nil, ErrOrderNotFound
	}
	if order.Status != constants.OrderStatusPendingPayment {
		return nil, ErrOrderCancelNotAllowed
	}
	// 未支付订单取消时同步回滚优惠券用量
	if err := s.cancelOrderWithChildren(order, true); err != nil {
		if errors.Is(err, ErrOrderCancelNotAllowed) {
			return nil, err
		}
		return nil, ErrOrderUpdateFailed
	}
	if s.affiliateSvc != nil {
		if err := s.affiliateSvc.HandleOrderCanceled(order.ID, "order_canceled_by_user"); err != nil {
			logger.Warnw("affiliate_handle_order_canceled_failed",
				"order_id", order.ID,
				"error", err,
			)
		}
	}
	FillOrderItemsFromChildren(order)
	return order, nil
}

// UpdateOrderStatus 管理端更新订单状态
func (s *OrderService) UpdateOrderStatus(orderID uint, targetStatus string) (*orderdomain.Order, error) {
	order, err := s.orderStore.GetByID(orderID)
	if err != nil {
		return nil, ErrOrderFetchFailed
	}
	if order == nil {
		return nil, ErrOrderNotFound
	}

	target := strings.TrimSpace(targetStatus)
	if target == "" {
		return nil, ErrOrderStatusInvalid
	}
	if order.Status == target {
		return order, nil
	}
	// “已支付”只能由钱包原子扣款或经过验签、金额校验的支付回调驱动。
	// 管理端通用状态接口不得绕过支付事实直接触发库存、累计消费和交付副作用。
	if target == constants.OrderStatusPaid {
		return nil, ErrOrderStatusInvalid
	}
	isParent := order.ParentID == nil && len(order.Children) > 0
	if isParent {
		switch target {
		case constants.OrderStatusCanceled:
			if order.Status != constants.OrderStatusPendingPayment {
				return nil, ErrOrderStatusInvalid
			}
			if err := s.cancelOrderWithChildren(order, true); err != nil {
				if errors.Is(err, ErrOrderCancelNotAllowed) {
					return nil, ErrOrderStatusInvalid
				}
				return nil, ErrOrderUpdateFailed
			}
			if s.affiliateSvc != nil {
				if err := s.affiliateSvc.HandleOrderCanceled(order.ID, "order_canceled_by_admin"); err != nil {
					logger.Warnw("affiliate_handle_order_canceled_failed",
						"order_id", order.ID,
						"error", err,
					)
				}
			}
			return order, nil
		case constants.OrderStatusCompleted:
			if !canCompleteParentOrder(order) {
				return nil, ErrOrderStatusInvalid
			}
			now := time.Now()
			err = s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
				return s.completeParentOrderInTx(tx, order, now)
			})
			if err != nil {
				if errors.Is(err, ErrOrderStatusInvalid) {
					return nil, ErrOrderStatusInvalid
				}
				return nil, ErrOrderUpdateFailed
			}
			order.Status = constants.OrderStatusCompleted
			order.UpdatedAt = now
			for i := range order.Children {
				if order.Children[i].Status == constants.OrderStatusDelivered {
					order.Children[i].Status = constants.OrderStatusCompleted
					order.Children[i].UpdatedAt = now
				}
			}
			if s.queueClient != nil {
				if _, err := EnqueueStatusEmailTaskIfEligible(s.orderStore, s.queueClient, s.settingService, s.defaultEmailConfig, order.ID, constants.OrderStatusCompleted); err != nil {
					logger.Warnw("order_enqueue_status_email_failed",
						"order_id", order.ID,
						"target_order_id", order.ID,
						"status", constants.OrderStatusCompleted,
						"error", err,
					)
				}
			}
			return order, nil
		case constants.OrderStatusPartiallyRefunded, constants.OrderStatusRefunded:
			now := time.Now()
			err = s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
				orderStore := tx.Orders()
				updates := map[string]interface{}{"updated_at": now}
				if err := orderStore.UpdateStatus(order.ID, target, updates); err != nil {
					return ErrOrderUpdateFailed
				}
				for _, child := range order.Children {
					if child.Status == target {
						continue
					}
					if !IsTransitionAllowed(child.Status, target) {
						return ErrOrderStatusInvalid
					}
					if err := orderStore.UpdateStatus(child.ID, target, updates); err != nil {
						return ErrOrderUpdateFailed
					}
				}
				return nil
			})
			if err != nil {
				if errors.Is(err, ErrOrderStatusInvalid) {
					return nil, ErrOrderStatusInvalid
				}
				return nil, ErrOrderUpdateFailed
			}
			order.Status = target
			order.UpdatedAt = now
			for i := range order.Children {
				order.Children[i].Status = target
				order.Children[i].UpdatedAt = now
			}
			if s.queueClient != nil {
				if _, err := EnqueueStatusEmailTaskIfEligible(s.orderStore, s.queueClient, s.settingService, s.defaultEmailConfig, order.ID, target); err != nil {
					logger.Warnw("order_enqueue_status_email_failed",
						"order_id", order.ID,
						"target_order_id", order.ID,
						"status", target,
						"error", err,
					)
				}
			}
			return order, nil
		default:
			return nil, ErrOrderStatusInvalid
		}
	}
	if !IsTransitionAllowed(order.Status, target) {
		return nil, ErrOrderStatusInvalid
	}
	// 子订单不能单独取消：父订单的钱包扣款与优惠券不会随之回滚，
	// 且父订单后续支付会把已取消的子订单重新置为已支付。取消须针对父订单。
	if target == constants.OrderStatusCanceled && order.ParentID != nil {
		return nil, ErrOrderStatusInvalid
	}

	now := time.Now()
	updates := map[string]interface{}{
		"updated_at": now,
	}
	if target == constants.OrderStatusCanceled {
		updates["canceled_at"] = now
	}

	if target == constants.OrderStatusCanceled {
		err = s.orderStore.WithinTransaction(func(tx ordercontract.Transaction) error {
			return s.cancelSingleOrderInTx(tx, order, target, updates)
		})
		if errors.Is(err, ErrOrderStatusInvalid) {
			return nil, err
		}
	} else {
		err = s.orderStore.UpdateStatus(order.ID, target, updates)
	}
	if err != nil {
		return nil, ErrOrderUpdateFailed
	}
	if target == constants.OrderStatusCanceled && s.affiliateSvc != nil {
		if err := s.affiliateSvc.HandleOrderCanceled(order.ID, "order_canceled_by_admin"); err != nil {
			logger.Warnw("affiliate_handle_order_canceled_failed",
				"order_id", order.ID,
				"error", err,
			)
		}
	}
	order.Status = target
	order.UpdatedAt = now
	if v, ok := updates["canceled_at"]; ok {
		if t, ok := v.(time.Time); ok {
			order.CanceledAt = &t
		}
	}
	if order.ParentID != nil {
		parentStatus, syncErr := SyncParentStatus(s.orderStore, *order.ParentID, now)
		if syncErr != nil {
			logger.Warnw("order_sync_parent_status_failed",
				"order_id", order.ID,
				"parent_order_id", *order.ParentID,
				"target_status", target,
				"error", syncErr,
			)
		} else if s.queueClient != nil {
			status := parentStatus
			if status == "" {
				status = target
			}
			if status != constants.OrderStatusCanceled {
				if _, err := EnqueueStatusEmailTaskIfEligible(s.orderStore, s.queueClient, s.settingService, s.defaultEmailConfig, *order.ParentID, status); err != nil {
					logger.Warnw("order_enqueue_status_email_failed",
						"order_id", order.ID,
						"target_order_id", *order.ParentID,
						"status", status,
						"error", err,
					)
				}
			}
		}
	} else if s.queueClient != nil && target != constants.OrderStatusCanceled {
		if _, err := EnqueueStatusEmailTaskIfEligible(s.orderStore, s.queueClient, s.settingService, s.defaultEmailConfig, order.ID, target); err != nil {
			logger.Warnw("order_enqueue_status_email_failed",
				"order_id", order.ID,
				"target_order_id", order.ID,
				"status", target,
				"error", err,
			)
		}
	}
	FillOrderItemsFromChildren(order)
	return order, nil
}

func (s *OrderService) completeParentOrderInTx(tx ordercontract.Transaction, order *orderdomain.Order, now time.Time) error {
	if order == nil {
		return ErrOrderNotFound
	}
	orderStore := tx.Orders()
	updates := map[string]interface{}{"updated_at": now}
	if err := orderStore.UpdateStatus(order.ID, constants.OrderStatusCompleted, updates); err != nil {
		return ErrOrderUpdateFailed
	}
	for _, child := range order.Children {
		if child.Status == constants.OrderStatusCompleted {
			continue
		}
		if child.Status != constants.OrderStatusDelivered {
			return ErrOrderStatusInvalid
		}
		if err := orderStore.UpdateStatus(child.ID, constants.OrderStatusCompleted, updates); err != nil {
			return ErrOrderUpdateFailed
		}
	}
	return nil
}

func (s *OrderService) cancelSingleOrderInTx(tx ordercontract.Transaction, order *orderdomain.Order, target string, updates map[string]interface{}) error {
	if order == nil {
		return ErrOrderNotFound
	}
	orderStore := tx.Orders()
	// 单单和子单的后台取消入口也必须串行检查父订单的支付状态。
	rootID := order.ID
	if order.ParentID != nil {
		rootID = *order.ParentID
	}
	parent, err := orderStore.GetByIDForUpdate(rootID)
	if err != nil || parent == nil {
		return ErrOrderFetchFailed
	}
	if parent.Status != constants.OrderStatusPendingPayment || parent.PaidAt != nil {
		return ErrOrderStatusInvalid
	}
	review, err := PaymentReviewRequired(orderStore, rootID)
	if err != nil {
		return err
	}
	if review {
		return ErrOrderStatusInvalid
	}
	productRepo := tx.Products()
	productSKURepo := tx.ProductSKUs()
	if err := orderStore.UpdateStatus(order.ID, target, updates); err != nil {
		return ErrOrderUpdateFailed
	}
	secretRepo := tx.CardSecrets()
	if _, err := secretRepo.ReleaseByOrder(order.ID); err != nil {
		return err
	}
	if err := releaseManualStockByItems(productRepo, productSKURepo, order.Items); err != nil {
		return err
	}
	if s.walletService != nil {
		if _, err := ReleaseWalletBalance(s.walletService, tx, order, constants.WalletTxnTypeOrderRefund, "订单取消退回余额"); err != nil {
			return err
		}
	}
	if target == constants.OrderStatusCanceled {
		expiredAt := time.Now()
		if v, ok := updates["canceled_at"]; ok {
			if t, ok := v.(time.Time); ok {
				expiredAt = t
			}
		}
		if _, err := tx.ExpirePendingPaymentsByOrderIDs([]uint{order.ID}, expiredAt); err != nil {
			return err
		}
	}
	return nil
}

// CancelExpiredOrder 超时取消订单
func (s *OrderService) CancelExpiredOrder(orderID uint) (*orderdomain.Order, error) {
	if orderID == 0 {
		return nil, ErrOrderNotFound
	}
	order, err := s.orderStore.GetByID(orderID)
	if err != nil {
		return nil, ErrOrderFetchFailed
	}
	if order == nil {
		return nil, ErrOrderNotFound
	}
	if order.Status != constants.OrderStatusPendingPayment {
		return order, nil
	}
	if order.ExpiresAt == nil {
		return order, nil
	}
	now := time.Now()
	if order.ExpiresAt.After(now) {
		return order, nil
	}
	if err := s.cancelOrderWithChildren(order, false); err != nil {
		return nil, err
	}
	if s.affiliateSvc != nil {
		if err := s.affiliateSvc.HandleOrderCanceled(order.ID, "order_expired_canceled"); err != nil {
			logger.Warnw("affiliate_handle_order_canceled_failed",
				"order_id", order.ID,
				"error", err,
			)
		}
	}
	FillOrderItemsFromChildren(order)
	return order, nil
}

func canCompleteParentOrder(order *orderdomain.Order) bool {
	if order == nil {
		return false
	}
	if order.Status != constants.OrderStatusDelivered {
		return false
	}
	for _, child := range order.Children {
		if child.Status != constants.OrderStatusDelivered && child.Status != constants.OrderStatusCompleted {
			return false
		}
	}
	return true
}

func IsTransitionAllowed(current, target string) bool {
	if current == target {
		return true
	}
	nexts, ok := allowedTransitions[current]
	if !ok {
		return false
	}
	return nexts[target]
}

// ReopenCanceledOrderInTx 在调用方事务内把已取消（且从未支付）的父订单重开为待支付：
// 父子订单状态回到 pending_payment，并重新占用自动发货卡密与优惠券用量。
//
// 它只做"撤销取消"，不处理支付事实；调用方必须在同一事务内紧接着把订单标记为已支付。
// 卡密库存不足时返回 ErrCardSecretInsufficient，由事务整体回滚。
// 已释放的优惠券须按下单时相同的规则重新占用，名额不足时整体回滚。
func ReopenCanceledOrderInTx(tx ordercontract.Transaction, order *orderdomain.Order, now time.Time) error {
	if tx == nil || order == nil {
		return ErrOrderNotFound
	}
	if order.ParentID != nil || order.PaidAt != nil || order.Status != constants.OrderStatusCanceled {
		return ErrOrderStatusInvalid
	}

	orderStore := tx.Orders()
	reopenUpdates := func() map[string]interface{} {
		return map[string]interface{}{"canceled_at": nil, "updated_at": now}
	}
	if err := orderStore.UpdateStatus(order.ID, constants.OrderStatusPendingPayment, reopenUpdates()); err != nil {
		return ErrOrderUpdateFailed
	}
	order.Status = constants.OrderStatusPendingPayment
	order.CanceledAt = nil
	order.UpdatedAt = now

	// 重新占用自动发货卡密与人工库存：取消时两者都已释放。
	// 人工库存必须在这里重新占用，否则随后 markOrderPaid 的 ConsumeManualStock 只看 locked 总量，
	// 会扣掉其他待支付订单占着的库存。库存不足时整体回滚。
	secretRepo := tx.CardSecrets()
	productRepo := tx.Products()
	productSKURepo := tx.ProductSKUs()
	if len(order.Children) > 0 {
		for idx := range order.Children {
			child := &order.Children[idx]
			if err := orderStore.UpdateStatus(child.ID, constants.OrderStatusPendingPayment, reopenUpdates()); err != nil {
				return ErrOrderUpdateFailed
			}
			child.Status = constants.OrderStatusPendingPayment
			child.CanceledAt = nil
			child.UpdatedAt = now
			if err := reserveAutoSecretsByItems(secretRepo, child.ID, child.Items, now); err != nil {
				return err
			}
			if err := reserveManualStockByItems(productRepo, productSKURepo, child.Items); err != nil {
				return err
			}
		}
	} else {
		if err := reserveAutoSecretsByItems(secretRepo, order.ID, order.Items, now); err != nil {
			return err
		}
		if err := reserveManualStockByItems(productRepo, productSKURepo, order.Items); err != nil {
			return err
		}
	}

	return RestoreCouponUsageInTx(tx, order, now)
}

// reserveAutoSecretsByItems 为自动发货订单项占用可用卡密。
// 先释放该订单名下残留的占用，避免与新占用叠加造成泄漏。
func reserveAutoSecretsByItems(secretRepo cardsecretcontract.Repository, ownerOrderID uint, items []orderdomain.OrderItem, now time.Time) error {
	if _, err := secretRepo.ReleaseByOrder(ownerOrderID); err != nil {
		return err
	}
	for _, item := range items {
		if strings.TrimSpace(item.FulfillmentType) != constants.FulfillmentTypeAuto {
			continue
		}
		if item.ProductID == 0 || item.Quantity <= 0 {
			continue
		}
		rows, err := secretRepo.ListAvailableByProductForUpdate(item.ProductID, item.SKUID, item.Quantity)
		if err != nil {
			return err
		}
		if len(rows) < item.Quantity {
			return ErrCardSecretInsufficient
		}
		ids := make([]uint, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		affected, err := secretRepo.Reserve(ids, ownerOrderID, now)
		if err != nil {
			return err
		}
		if int(affected) != len(ids) {
			return ErrCardSecretInsufficient
		}
	}
	return nil
}

func checkCouponQuota(coupon *coupondomain.Coupon, usages couponcontract.UsageRepository, userID uint) error {
	if coupon.UsageLimit > 0 && coupon.UsedCount >= coupon.UsageLimit {
		return couponcontract.ErrUsageLimit
	}
	if coupon.PerUserLimit > 0 && userID != 0 {
		count, err := usages.CountByUser(coupon.ID, userID)
		if err != nil {
			return err
		}
		if int(count) >= coupon.PerUserLimit {
			return couponcontract.ErrPerUserLimit
		}
	}
	return nil
}

// RestoreCouponUsageInTx 在已锁定父订单的事务中恢复用券，已占用的名额不重复计算。
// 仅检查总次数和每人次数，已删除的优惠券沿用原订单折扣。
func RestoreCouponUsageInTx(tx ordercontract.Transaction, order *orderdomain.Order, now time.Time) error {
	if order.CouponID == nil || *order.CouponID == 0 {
		return nil
	}
	usageRepo := tx.CouponUsages()
	usages, err := usageRepo.ListByOrderID(order.ID)
	if err != nil {
		return err
	}
	if len(usages) > 0 {
		return nil
	}
	couponRepo := tx.Coupons()
	coupon, err := couponRepo.GetByIDForUpdate(*order.CouponID)
	if err != nil {
		return err
	}
	if coupon == nil {
		return nil
	}
	if err := checkCouponQuota(coupon, usageRepo, order.UserID); err != nil {
		return err
	}
	if err := usageRepo.Create(&coupondomain.CouponUsage{
		CouponID:       coupon.ID,
		UserID:         order.UserID,
		OrderID:        order.ID,
		DiscountAmount: order.DiscountAmount,
		CreatedAt:      now,
	}); err != nil {
		return err
	}
	return couponRepo.IncrementUsedCount(coupon.ID, 1)
}
