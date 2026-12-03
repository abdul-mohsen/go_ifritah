package helpers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"afrita/config"
	"afrita/models"
)

// ListOpts carries the search/filter/pagination params that are sent
// to the backend on list-page requests. Empty fields are omitted from the
// JSON payload so the BE applies its defaults.
//
// Sort is FE-only (BE returns rows in canonical keyset order — see
// search-and-filters mailbox msg #10). Header-click sort happens
// client-side in static/js/script.js.
type ListOpts struct {
	Page        int    // 0-based page number
	PerPage     int    // page size; 0 means default
	Query       string // free-text search; BE matches against indexed fields
	State       string // textual int: "0", "1", "2", "3" — applied as int filter
	Stock       string // "in" / "out" (products only)
	VoucherType string // "disbursement" / "receipt" / "cash_box" (cash vouchers only)
	Role        string // "admin" / "manager" / "employee" (users only)

	// Typed carries per-resource typed-field filters (phone, vat_number,
	// commercial_registration, sequence_number, supplier_sequence_number,
	// part_number, barcode, vin, email). Keys are the canonical BE param
	// names locked in mailbox #19. Values are forwarded as top-level JSON
	// keys; the BE applies prefix-LIKE on indexed columns (or a digits-only
	// generated stored column for `phone`).
	Typed map[string]string
}

// MarshalListPayload builds the JSON request body for the BE list endpoints.
// Only set fields are included so the BE can apply its defaults.
func (o ListOpts) MarshalListPayload() []byte {
	page := o.Page
	if page < 0 {
		page = 0
	}
	perPage := o.PerPage
	if perPage <= 0 {
		perPage = 10
	}
	m := map[string]interface{}{
		"page_number": page,
		"page_size":   perPage,
	}
	if o.Query != "" {
		m["query"] = o.Query
	}
	if o.State != "" {
		if v, err := strconv.Atoi(o.State); err == nil {
			m["state"] = v
		}
	}
	if o.Stock != "" {
		m["stock"] = o.Stock
	}
	if o.VoucherType != "" {
		m["voucher_type"] = o.VoucherType
	}
	if o.Role != "" {
		m["role"] = o.Role
	}
	for k, v := range o.Typed {
		if k == "" || v == "" {
			continue
		}
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

// ListMeta is the pagination envelope returned by list endpoints. Empty
// fields mean the BE didn't supply that value; FE renders accordingly.
type ListMeta struct {
	Total      int    `json:"total"`
	Page       int    `json:"page"`
	PerPage    int    `json:"per_page"`
	NextCursor string `json:"next_cursor,omitempty"`
	PrevCursor string `json:"prev_cursor,omitempty"`
}

// postListBytesContext does a single POST against a BE list endpoint and returns
// the raw response bytes while propagating ctx (traceparent + X-Request-ID).
func postListBytesContext(ctx context.Context, token, endpoint string, opts ListOpts) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	url := config.BackendDomain + endpoint
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBuffer(opts.MarshalListPayload()))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d for %s", resp.StatusCode, endpoint)
	}
	return io.ReadAll(resp.Body)
}

// FetchBranchesList — backend-driven branches list page.
func FetchBranchesList(token string, opts ListOpts) ([]models.Branch, error) {
	return FetchBranchesListContext(context.Background(), token, opts)
}

// FetchBranchesListContext — backend-driven branches list page propagating ctx.
func FetchBranchesListContext(ctx context.Context, token string, opts ListOpts) ([]models.Branch, error) {
	body, err := postListBytesContext(ctx, token, "/api/v2/branch/all", opts)
	if err != nil {
		return nil, err
	}
	return decodeListResponse[models.Branch](body)
}

// FetchClientsList — backend-driven clients list page.
func FetchClientsList(token string, opts ListOpts) ([]models.Client, error) {
	return FetchClientsListContext(context.Background(), token, opts)
}

// FetchClientsListContext — backend-driven clients list page propagating ctx.
func FetchClientsListContext(ctx context.Context, token string, opts ListOpts) ([]models.Client, error) {
	body, err := postListBytesContext(ctx, token, "/api/v2/client/all", opts)
	if err != nil {
		return nil, err
	}
	return decodeListResponse[models.Client](body)
}

// FetchSuppliersList — backend-driven suppliers list page.
func FetchSuppliersList(token string, opts ListOpts) ([]models.Supplier, error) {
	return FetchSuppliersListContext(context.Background(), token, opts)
}

// FetchSuppliersListContext — backend-driven suppliers list page propagating ctx.
func FetchSuppliersListContext(ctx context.Context, token string, opts ListOpts) ([]models.Supplier, error) {
	body, err := postListBytesContext(ctx, token, "/api/v2/supplier/all", opts)
	if err != nil {
		return nil, err
	}
	return decodeSupplierList(body)
}

// FetchStoresList — backend-driven stores list page. The /stores/all endpoint
// is GET-only today; pass page_number / page_size / query as URL params.
func FetchStoresList(token string, opts ListOpts) ([]models.Store, error) {
	return FetchStoresListContext(context.Background(), token, opts)
}

// FetchStoresListContext — backend-driven stores list page propagating ctx.
func FetchStoresListContext(ctx context.Context, token string, opts ListOpts) ([]models.Store, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	url := config.BackendDomain + "/api/v2/stores/all"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	q := req.URL.Query()
	if opts.Query != "" {
		q.Set("query", opts.Query)
	}
	if opts.PerPage > 0 {
		q.Set("page_size", strconv.Itoa(opts.PerPage))
	}
	q.Set("page_number", strconv.Itoa(opts.Page))
	req.URL.RawQuery = q.Encode()
	resp, err := DoAuthedRequest(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return decodeListResponse[models.Store](body)
}

// FetchProductsList — backend-driven products list page.
func FetchProductsList(token string, opts ListOpts) ([]models.Product, error) {
	return FetchProductsListContext(context.Background(), token, opts)
}

// FetchProductsListContext — backend-driven products list page propagating ctx.
func FetchProductsListContext(ctx context.Context, token string, opts ListOpts) ([]models.Product, error) {
	body, err := postListBytesContext(ctx, token, "/api/v2/product/all", opts)
	if err != nil {
		return nil, err
	}
	// The backend returns numeric fields (price, cost_price, quantity) as JSON
	// numbers, not strings, so direct struct unmarshaling leaves those fields
	// as "". Always decode via the map path so CoerceFloat picks them up.
	items, itemErr := decodeListResponse[map[string]interface{}](body)
	if itemErr != nil {
		// Last-resort: try the typed decode — it will have empty price fields
		// but at least returns something usable for non-numeric-field consumers.
		products, typedErr := decodeListResponse[models.Product](body)
		if typedErr != nil {
			return nil, itemErr
		}
		return products, nil
	}
	products := make([]models.Product, 0, len(items))
	for _, item := range items {
		id := 0
		if v, ok := CoerceFloat(item["id"]); ok {
			id = int(v)
		}
		// Fall back to article_id for older BE responses that use it instead of id.
		if id == 0 {
			if v, ok := CoerceFloat(item["article_id"]); ok {
				id = int(v)
			}
		}
		qty := ""
		if v, ok := item["quantity"].(string); ok {
			qty = v
		} else if v, ok := CoerceFloat(item["quantity"]); ok {
			// %g switches to scientific for >=1e6, which is wrong for
			// inventory quantities; FormatFloat with prec=-1 keeps decimal
			// form and the shortest representation that round-trips.
			qty = strconv.FormatFloat(v, 'f', -1, 64)
		}
		price := ""
		if v, ok := item["price"].(string); ok {
			price = v
		} else if v, ok := CoerceFloat(item["price"]); ok {
			price = strconv.FormatFloat(v, 'f', -1, 64)
		}
		partName := ""
		if v, ok := item["part_name"].(string); ok {
			partName = v
		}
		if partName == "" {
			if v, ok := item["name"].(string); ok {
				partName = v
			}
		}
		shelfNumber := ""
		if v, ok := item["shelf_number"].(string); ok {
			shelfNumber = v
		}
		costPrice := ""
		if v, ok := item["cost_price"].(string); ok {
			costPrice = v
		} else if v, ok := CoerceFloat(item["cost_price"]); ok {
			costPrice = strconv.FormatFloat(v, 'f', -1, 64)
		}
		storeID := 0
		if v, ok := CoerceFloat(item["store_id"]); ok {
			storeID = int(v)
		}
		products = append(products, models.Product{
			ID: id, PartName: partName, Quantity: qty, Price: price,
			CostPrice: costPrice, ShelfNumber: shelfNumber, StoreID: storeID,
		})
	}
	for i, p := range products {
		if p.ID == 0 && p.PartID > 0 {
			products[i].ID = p.PartID
		}
		if products[i].PartName == "" && products[i].Name != "" {
			products[i].PartName = products[i].Name
		}
	}
	return products, nil
}

// FetchOrdersList — backend-driven orders list page.
func FetchOrdersList(token string, opts ListOpts) ([]map[string]interface{}, error) {
	return FetchOrdersListContext(context.Background(), token, opts)
}

// FetchOrdersListContext — backend-driven orders list page propagating ctx.
func FetchOrdersListContext(ctx context.Context, token string, opts ListOpts) ([]map[string]interface{}, error) {
	body, err := postListBytesContext(ctx, token, "/api/v2/order/all", opts)
	if err != nil {
		return nil, err
	}
	return decodeListResponse[map[string]interface{}](body)
}
