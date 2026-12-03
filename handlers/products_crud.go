package handlers

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"afrita/config"
	"afrita/helpers"
	"afrita/models"

	"github.com/gorilla/mux"
)

// unmarshalProduct decodes backend JSON into a Product, applying name fallbacks.
func unmarshalProduct(data []byte) models.Product {
	var p models.Product
	_ = json.Unmarshal(data, &p)
	if p.PartName == "" && p.Name != "" {
		p.PartName = p.Name
	}
	return p
}

// HandleProducts displays the products list page
func HandleProducts(w http.ResponseWriter, r *http.Request) {
	token, ok := helpers.GetTokenOrRedirect(w, r)
	if !ok {
		return
	}

	stockFilter := r.URL.Query().Get("stock")
	query := r.URL.Query().Get("q")
	typed := helpers.TypedListFilters("products", r.URL.Query())

	// Search/filter/sort are 100% backend-driven on this branch.
	products, err := helpers.FetchProductsListContext(r.Context(), token, helpers.ListOpts{
		Page:    0,
		PerPage: 10000,
		Query:   query,
		Stock:   stockFilter,
		Typed:   typed,
	})
	backendErr := ""
	if err != nil {
		if helpers.IsUnauthorizedError(err) {
			helpers.HandleUnauthorized(w, r)
			return
		}
		log.Printf("[products] backend list fetch failed: %v", err)
		products = []models.Product{}
		backendErr = "تعذر تحميل المنتجات من الخادم حالياً"
	}
	helpers.EnrichProductPartNamesContext(r.Context(), products, token)

	page := helpers.ParseIntValue(r.URL.Query().Get("page"))
	perPage := helpers.ParseIntValue(r.URL.Query().Get("per"))
	pagedProducts, pagination := helpers.PaginateSlice(products, page, perPage)
	prevPage := -1
	nextPage := -1
	if pagination.Page > 0 {
		prevPage = pagination.Page - 1
	}
	if pagination.Page < pagination.TotalPages-1 {
		nextPage = pagination.Page + 1
	}

	helpers.Render(w, r, "products", map[string]interface{}{
		"title":      "المنتجات",
		"products":   pagedProducts,
		"stock":      stockFilter,
		"query":      query,
		"pagination": pagination,
		"prev_page":  prevPage,
		"next_page":  nextPage,
		"error":      backendErr,
	})
}

// HandleAddProduct displays the add product form
func HandleAddProduct(w http.ResponseWriter, r *http.Request) {
	token, ok := helpers.GetTokenOrRedirect(w, r)
	if !ok {
		return
	}

	stores, err := helpers.FetchStoresContext(r.Context(), token)
	if err != nil {
		stores = []models.Store{}
	}

	helpers.Render(w, r, "add-product", map[string]interface{}{
		"title":  "إضافة منتج",
		"stores": stores,
	})
}

// HandleProductDetail displays product details
func HandleProductDetail(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	token, ok := helpers.GetTokenOrRedirect(w, r)
	if !ok {
		return
	}

	var product models.Product
	found := false
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, config.BackendDomain+"/api/v2/product/"+id, nil)
	resp, err := helpers.DoAuthedRequest(req, token)
	if err == nil && resp.StatusCode == 200 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		product = unmarshalProduct(bodyBytes)
		if product.ID > 0 {
			found = true
		}
	} else {
		if resp != nil {
			resp.Body.Close()
		}
	}

	if !found {
		prodID := helpers.ParseIntValue(id)
		products, _ := helpers.FetchProductsContext(r.Context(), token)
		for _, p := range products {
			if p.ID == prodID || p.PartID == prodID {
				product = p
				found = true
				break
			}
		}
		if !found {
			product = models.Product{ID: prodID}
		}
	}

	// Enrich part name from parts API if not set
	if product.PartName == "" && product.PartID > 0 {
		if nameMap, err := helpers.FetchPartNamesContext(r.Context(), token); err == nil {
			if name, ok := nameMap[product.PartID]; ok {
				product.PartName = name
			}
		}
	}

	storeName := ""
	if product.StoreID > 0 {
		stores, _ := helpers.FetchStoresContext(r.Context(), token)
		for _, s := range stores {
			if s.ID == product.StoreID {
				storeName = s.Name
				break
			}
		}
	}

	helpers.Render(w, r, "product-detail", map[string]interface{}{
		"title":      "تفاصيل المنتج",
		"product":    product,
		"store_name": storeName,
	})
}

// HandleEditProduct displays the edit product form
func HandleEditProduct(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	token, ok := helpers.GetTokenOrRedirect(w, r)
	if !ok {
		return
	}

	stores, _ := helpers.FetchStoresContext(r.Context(), token)
	if stores == nil {
		stores = []models.Store{}
	}

	req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, config.BackendDomain+"/api/v2/product/"+id, nil)
	resp, err := helpers.DoAuthedRequest(req, token)
	var product models.Product
	if err == nil && resp.StatusCode == 200 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		product = unmarshalProduct(bodyBytes)
	} else {
		if resp != nil {
			resp.Body.Close()
		}
		product = models.Product{ID: helpers.ParseIntValue(id)}
	}

	// Enrich part name
	if product.PartName == "" && product.PartID > 0 {
		if nameMap, err := helpers.FetchPartNamesContext(r.Context(), token); err == nil {
			if name, ok := nameMap[product.PartID]; ok {
				product.PartName = name
			}
		}
	}

	helpers.Render(w, r, "edit-product", map[string]interface{}{
		"title":   "تعديل المنتج",
		"id":      id,
		"product": product,
		"stores":  stores,
	})
}

// HandleCreateProduct creates new products (supports multiple at once).
// Backend expects: {"store_id": int, "products": [{id, quantity, price, shelf_number, cost_price}, ...]}
func HandleCreateProduct(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	token, ok := helpers.GetTokenOrRedirect(w, r)
	if !ok {
		return
	}

	storeIDStr := r.FormValue("store_id")
	quantities := r.Form["quantity[]"]
	prices := r.Form["price[]"]
	costPrices := r.Form["cost_price[]"]
	shelfNumbers := r.Form["shelf_number[]"]
	partNames := r.Form["part_name[]"]

	// Validate: need at least store_id and one product row
	if storeIDStr == "" || len(quantities) == 0 {
		stores, _ := helpers.FetchStoresContext(r.Context(), token)
		if stores == nil {
			stores = []models.Store{}
		}
		data := helpers.RenderFormWithErrors(map[string]interface{}{
			"title":  "إضافة منتج",
			"stores": stores,
		}, map[string]string{"store_id": "يرجى اختيار المخزن"}, nil)
		helpers.Render(w, r, "add-product", data)
		return
	}

	// Validate each product row has quantity, price, and a free-text part name.
	for i := range quantities {
		partName := ""
		if i < len(partNames) {
			partName = strings.TrimSpace(partNames[i])
		}
		if strings.TrimSpace(quantities[i]) == "" || i >= len(prices) ||
			strings.TrimSpace(prices[i]) == "" || partName == "" {
			stores, _ := helpers.FetchStoresContext(r.Context(), token)
			if stores == nil {
				stores = []models.Store{}
			}
			data := helpers.RenderFormWithErrors(map[string]interface{}{
				"title":  "إضافة منتج",
				"stores": stores,
			}, map[string]string{"products": "يرجى إدخال اسم القطعة وتعبئة الكمية والسعر لكل منتج"}, nil)
			helpers.Render(w, r, "add-product", data)
			return
		}
	}

	storeID, _ := strconv.Atoi(storeIDStr)

	// Build products array. Backend AddQuantity accepts EITHER product_id
	// (linked OEM article) OR name (free text). Since the UI is a free-text
	// input, we omit product_id and always send name.
	products := make([]map[string]interface{}, 0, len(quantities))
	for i := range quantities {
		qty := 0
		price := 0
		costPrice := 0
		shelfNum := ""
		if i < len(quantities) {
			qty, _ = strconv.Atoi(quantities[i])
		}
		if i < len(prices) {
			price, _ = strconv.Atoi(prices[i])
		}
		if i < len(costPrices) {
			costPrice, _ = strconv.Atoi(costPrices[i])
		}
		if i < len(shelfNumbers) {
			shelfNum = shelfNumbers[i]
		}
		partName := ""
		if i < len(partNames) {
			partName = strings.TrimSpace(partNames[i])
		}
		products = append(products, map[string]interface{}{
			"quantity":     qty,
			"price":        price,
			"cost_price":   costPrice,
			"shelf_number": shelfNum,
			"name":         partName,
		})
	}

	payloadMap := map[string]interface{}{
		"store_id": storeID,
		"products": products,
	}
	jsonPayload, _ := json.Marshal(payloadMap)
	sanitizedPartNames := make([]string, len(partNames))
	for i, p := range partNames {
		sanitizedPartNames[i] = helpers.SanitizeForLog(p)
	}
	log.Printf("[CREATE PRODUCT] Product names: %v", sanitizedPartNames)
	log.Printf("[CREATE PRODUCT] Payload: %s", helpers.SanitizeForLog(string(jsonPayload)))

	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, config.BackendDomain+"/api/v2/product", bytes.NewBuffer(jsonPayload))
	req.Header.Set("Content-Type", "application/json")
	resp, err := helpers.DoAuthedRequest(req, token)
	if err != nil {
		helpers.WriteErrorResponse(w, http.StatusInternalServerError, nil, "")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		log.Printf("[CREATE PRODUCT] Backend error: %d body=[%s]", resp.StatusCode, string(respBody))
		helpers.WriteErrorResponse(w, resp.StatusCode, nil, "فشل في إنشاء المنتج")
		return
	}

	helpers.APICache.Delete("products")
	helpers.WriteSuccessRedirect(w, "/dashboard/products", "تم إنشاء المنتج بنجاح")
}

// HandleUpdateProduct updates an existing product
func HandleUpdateProduct(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	vars := mux.Vars(r)
	id := vars["id"]
	token, ok := helpers.GetTokenOrRedirect(w, r)
	if !ok {
		return
	}

	// Server-side validation
	errs := helpers.Validate([]helpers.FieldRule{
		{Field: "price", Value: r.FormValue("price"), Required: true, Label: "سعر القطعة"},
		{Field: "store_id", Value: r.FormValue("store_id"), Required: true, Label: "المخزن"},
	})
	if errs != nil {
		stores, _ := helpers.FetchStoresContext(r.Context(), token)
		if stores == nil {
			stores = []models.Store{}
		}
		oldValues := helpers.OldValues([]string{"price", "store_id"}, r.FormValue)
		data := helpers.RenderFormWithErrors(map[string]interface{}{
			"title":   "تعديل المنتج",
			"id":      id,
			"product": models.Product{ID: helpers.ParseIntValue(id)},
			"stores":  stores,
		}, errs, oldValues)
		helpers.Render(w, r, "edit-product", data)
		return
	}

	storeID, _ := strconv.Atoi(r.FormValue("store_id"))
	productID := helpers.ParseIntValue(id)
	price, _ := strconv.Atoi(r.FormValue("price"))
	qty, _ := strconv.Atoi(r.FormValue("quantity"))
	costPrice, _ := strconv.Atoi(r.FormValue("cost_price"))
	shelfNumber := r.FormValue("shelf_number")
	if qty == 0 {
		qty = 1
	}

	payloadMap := map[string]interface{}{
		"store_id": storeID,
		"products": []map[string]interface{}{
			{
				"product_id":   productID,
				"quantity":     qty,
				"price":        price,
				"cost_price":   costPrice,
				"shelf_number": shelfNumber,
			},
		},
	}
	jsonPayload, _ := json.Marshal(payloadMap)

	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPut, config.BackendDomain+"/api/v2/product/"+id, bytes.NewBuffer(jsonPayload))
	req.Header.Set("Content-Type", "application/json")
	resp, err := helpers.DoAuthedRequest(req, token)
	if err != nil {
		helpers.WriteErrorResponse(w, http.StatusInternalServerError, nil, "")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		helpers.WriteErrorResponse(w, resp.StatusCode, nil, "فشل في تحديث المنتج")
		return
	}

	helpers.APICache.Delete("products")
	helpers.WriteSuccessRedirect(w, "/dashboard/products", "تم تحديث المنتج بنجاح")
}

// HandleDeleteProduct deletes a product
func HandleDeleteProduct(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]
	token, ok := helpers.GetTokenOrRedirect(w, r)
	if !ok {
		return
	}

	req, _ := http.NewRequestWithContext(r.Context(), http.MethodDelete, config.BackendDomain+"/api/v2/product/"+id, nil)
	resp, err := helpers.DoAuthedRequest(req, token)
	if err != nil {
		helpers.WriteErrorResponse(w, http.StatusInternalServerError, nil, "")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		helpers.WriteErrorResponse(w, resp.StatusCode, nil, "فشل في حذف المنتج")
		return
	}

	helpers.APICache.Delete("products")
	helpers.WriteSuccessRedirect(w, "/dashboard/products", "تم حذف المنتج بنجاح")
}
