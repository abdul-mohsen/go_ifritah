package helpers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"

	"afrita/config"
	"afrita/models"
)

// SubmitStockAdjustment sends a stock adjustment to the backend.
func SubmitStockAdjustment(token string, adj models.StockAdjustRequest) error {
	return SubmitStockAdjustmentContext(context.Background(), token, adj)
}

// SubmitStockAdjustmentContext sends a stock adjustment propagating ctx.
func SubmitStockAdjustmentContext(ctx context.Context, token string, adj models.StockAdjustRequest) error {
	if ctx == nil {
		ctx = context.Background()
	}
	payload, _ := json.Marshal(adj)
	log.Printf("🔵 [API REQUEST] POST %s/api/v2/stock/adjust | payload: %s", config.BackendDomain, string(payload))

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, config.BackendDomain+"/api/v2/stock/adjust", bytes.NewBuffer(payload))
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("backend status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// FetchStockMovements fetches stock movement history for a product.
func FetchStockMovements(token string, productID string) ([]models.StockMovement, error) {
	return FetchStockMovementsContext(context.Background(), token, productID)
}

// FetchStockMovementsContext fetches stock movement history propagating ctx.
func FetchStockMovementsContext(ctx context.Context, token string, productID string) ([]models.StockMovement, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	log.Printf("🔵 [API REQUEST] GET %s/api/v2/stock/movements/%s", config.BackendDomain, productID)

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, config.BackendDomain+"/api/v2/stock/movements/"+productID, nil)
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var movements []models.StockMovement
	if err := json.Unmarshal(bodyBytes, &movements); err != nil {
		// Try wrapper
		var wrapper map[string]json.RawMessage
		if json.Unmarshal(bodyBytes, &wrapper) == nil {
			if raw, ok := wrapper["data"]; ok {
				json.Unmarshal(raw, &movements)
			}
		}
	}
	if movements == nil {
		movements = []models.StockMovement{}
	}
	return movements, nil
}

// CheckStockAvailability checks stock for invoice items.
func CheckStockAvailability(token string, items []models.StockCheckItem) (models.StockCheckResponse, error) {
	return CheckStockAvailabilityContext(context.Background(), token, items)
}

// CheckStockAvailabilityContext checks stock availability propagating ctx.
func CheckStockAvailabilityContext(ctx context.Context, token string, items []models.StockCheckItem) (models.StockCheckResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	payload, _ := json.Marshal(map[string]interface{}{"items": items})
	log.Printf("🔵 [API REQUEST] POST %s/api/v2/stock/check", config.BackendDomain)

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, config.BackendDomain+"/api/v2/stock/check", bytes.NewBuffer(payload))
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return models.StockCheckResponse{}, err
	}
	defer resp.Body.Close()

	var result models.StockCheckResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return models.StockCheckResponse{}, err
	}
	return result, nil
}

// FetchStockEnforcement fetches the current stock enforcement mode.
func FetchStockEnforcement(token string) (string, error) {
	return FetchStockEnforcementContext(context.Background(), token)
}

// FetchStockEnforcementContext fetches stock enforcement mode propagating ctx.
func FetchStockEnforcementContext(ctx context.Context, token string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	log.Printf("🔵 [API REQUEST] GET %s/api/v2/stock/enforcement", config.BackendDomain)

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, config.BackendDomain+"/api/v2/stock/enforcement", nil)
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return models.StockEnforcementDisable, err
	}
	defer resp.Body.Close()

	var result models.StockEnforcementResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return models.StockEnforcementDisable, err
	}
	return result.Mode, nil
}
