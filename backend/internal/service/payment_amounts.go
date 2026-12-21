package service

import (
	"regexp"
	"strings"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/shopspring/decimal"
)

var refundPaymentAmountPattern = regexp.MustCompile(`^[0-9]{1,18}(\.[0-9]{1,3})?$`)

func paymentCurrencyRefundAmounts(order *dbent.PaymentOrder, raw, currency string) (gatewayAmount, balanceAmount float64, err error) {
	raw = strings.TrimSpace(raw)
	if !refundPaymentAmountPattern.MatchString(raw) {
		return 0, 0, infraerrors.BadRequest("INVALID_REFUND_PAYMENT_AMOUNT", "请输入有效的本次退款金额")
	}
	requested, _ := decimal.NewFromString(raw)
	paid := decimal.NewFromFloat(order.PayAmount)
	credited := decimal.NewFromFloat(order.Amount)
	digits := int32(payment.CurrencyMaxFractionDigits(currency))
	if !requested.IsPositive() || !requested.Equal(requested.Round(digits)) || !paid.IsPositive() || !credited.IsPositive() {
		return 0, 0, infraerrors.BadRequest("INVALID_REFUND_PAYMENT_AMOUNT", "退款金额必须大于零，并符合原支付币种的小数位要求")
	}
	if requested.GreaterThan(paid) {
		return 0, 0, infraerrors.BadRequest("REFUND_PAYMENT_AMOUNT_EXCEEDED", "本次退款金额不能超过原订单实付金额")
	}
	gatewayAmount = requested.InexactFloat64()
	if payment.FormatAmountForCurrency(gatewayAmount, currency) != requested.StringFixed(digits) {
		return 0, 0, infraerrors.BadRequest("INVALID_REFUND_PAYMENT_AMOUNT", "退款金额无法按原支付币种精确提交")
	}
	balance := credited
	if requested.LessThan(paid) {
		balance = credited.Mul(requested).DivRound(paid, 8)
	}
	return gatewayAmount, balance.InexactFloat64(), nil
}

func calculateGatewayRefundAmount(orderAmount, payAmount, refundAmount float64, currency string) float64 {
	if orderAmount <= 0 || payAmount <= 0 || refundAmount <= 0 {
		return 0
	}
	fractionDigits := int32(payment.CurrencyMaxFractionDigits(currency))
	return decimal.NewFromFloat(payAmount).
		Mul(decimal.NewFromFloat(refundAmount)).
		Div(decimal.NewFromFloat(orderAmount)).
		Round(fractionDigits).
		InexactFloat64()
}
