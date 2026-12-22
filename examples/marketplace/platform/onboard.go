package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zkrebbekx/flexitype/client"
)

// The errors that this file returns. Test for them with errors.Is.
var (
	errAlreadyBound     = errors.New("is already bound to tenant")
	errNoStorefront     = errors.New("no storefront is deployed for")
	errStorefrontStatus = errors.New("status")
)

// Errors that this file's tests inject.
var (
	errIDAndDisplayNameAre = errors.New("id and display_name are required")
)

// TemplateName is the curated schema bundle every merchant starts from. It
// lives in application/schema/templates/ecommerce.json and ships inside the
// flexitype binary.
//
// Applying a template — rather than sharing one schema — is what makes each
// merchant's `product` type its OWN. A merchant can rename a field, add a
// constraint or archive an attribute without touching any other merchant.
const TemplateName = "ecommerce"

// enforceActiveProductRules switches the template's `status = active` rules
// from reporting the gap to refusing the write.
//
// `active` is a lifecycle state, not a fact someone is entering: a product a
// shopper can buy with no sku and no price is not a product that should exist,
// and this marketplace has no later gate that would catch one. That is the
// case `enforce: on_write` exists for — see docs/dependencies.md.
//
// It is done HERE rather than by shipping a second template, and the reason is
// worth reading if you are tempted by the other approach. A schema import
// deduplicates a dependency on its whole rule INCLUDING the effect, and it
// only ever creates or skips — it never updates. So applying a stricter
// variant of a template a tenant already has does not migrate the rule, it
// adds a second one alongside; the resolver then merges the pair into the
// stricter of the two, and there is no way back through templates. Updating
// the rule in place is the only form of this that stays idempotent, which is
// what the comment above claims about onboarding as a whole.
//
// This also shows the thing a template cannot: how to set the mode on a rule
// in your own schema.
func enforceActiveProductRules(ctx context.Context, c *client.Client) error {
	page, err := c.Dependencies().List(ctx, client.ListOptions{Limit: 100})
	if err != nil {
		return fmt.Errorf("list dependencies: %w", err)
	}
	for i := range page.Items {
		dep := &page.Items[i]
		if dep.Effect.Required == nil || !*dep.Effect.Required {
			continue // not a demand, so there is nothing to enforce
		}
		if dep.Effect.Enforce == string(enforceOnWrite) {
			continue // already switched by an earlier run
		}
		effect, err := json.Marshal(client.Effect{
			AllowedValues: dep.Effect.AllowedValues,
			Constraints:   dep.Effect.Constraints,
			Required:      dep.Effect.Required,
			Enforce:       string(enforceOnWrite),
		})
		if err != nil {
			return fmt.Errorf("encode effect: %w", err)
		}
		conditions, err := json.Marshal(dep.Conditions)
		if err != nil {
			return fmt.Errorf("encode conditions: %w", err)
		}
		// Update is a full replace, so the conditions and the rest of the
		// effect are sent back as they were read.
		_, err = c.Dependencies().Update(ctx, dep.ID, client.CreateDependencyInput{
			SourceAttributeID: dep.SourceAttributeID,
			TargetAttributeID: dep.TargetAttributeID,
			Conditions:        conditions,
			Effect:            effect,
			Description:       dep.Description,
		})
		if err != nil {
			return fmt.Errorf("update dependency %s: %w", dep.ID, err)
		}
	}
	return nil
}

// enforceOnWrite is the mode that refuses a write leaving the demand unmet.
const enforceOnWrite = "on_write"

// accountName is the service account the platform creates in each merchant
// tenant. One well-known name makes onboarding recognisable as idempotent.
const accountName = "marketplace-platform"

// subscriptionName is the storefront's webhook subscription inside a merchant
// tenant.
const subscriptionName = "marketplace-storefront"

// Onboarder provisions a merchant across flexitype and the storefront.
//
// Every step is idempotent, because onboarding is a multi-service sequence
// with no distributed transaction: a failure at step 4 leaves steps 1 to 3
// applied, and the only safe repair is to run the whole sequence again.
type Onboarder struct {
	store *Store
	// admin is an admin-scoped client. The provisioning control plane takes
	// the target tenant from the request, so ONE admin credential provisions
	// every merchant.
	admin *client.Client
	// newTenantClient builds a client bound to one merchant's token. It is a
	// field so a test can point it at its own service.
	newTenantClient func(token string) (*client.Client, error)

	// storefronts resolves a merchant to ITS storefront. One storefront serves
	// one merchant, so onboarding hands a credential to exactly one of them
	// and there is no service holding more than one.
	storefronts *StorefrontDirectory
	log         Logger
}

// NewOnboarder wires the onboarding usecase.
func NewOnboarder(store *Store, admin *client.Client, flexitypeURL string, storefronts *StorefrontDirectory, log Logger) *Onboarder {
	return &Onboarder{
		store: store,
		admin: admin,
		newTenantClient: func(token string) (*client.Client, error) {
			return client.New(flexitypeURL, client.WithToken(token), client.WithUserAgent("marketplace-platform"))
		},
		storefronts: storefronts,
		log:         log,
	}
}

// OnboardInput asks for a new merchant.
type OnboardInput struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Tenant      string `json:"tenant"`
}

// Onboard provisions a merchant and returns its record.
//
// Running it twice with the same input must neither duplicate anything nor
// fail. Each step below therefore reads before it writes, or uses an operation
// that is idempotent by construction.
func (o *Onboarder) Onboard(ctx context.Context, in OnboardInput) (Merchant, error) {
	if in.ID == "" || in.DisplayName == "" {
		return Merchant{}, errIDAndDisplayNameAre
	}
	tenant := in.Tenant
	if tenant == "" {
		tenant = in.ID
	}

	existing, found, err := o.store.Get(ctx, in.ID)
	if err != nil {
		return Merchant{}, err
	}
	if found && existing.Tenant != tenant {
		// Re-pointing a merchant at another tenant would silently orphan its
		// whole catalog, so it is refused rather than applied.
		return Merchant{}, fmt.Errorf("merchant %q %w %q", in.ID, errAlreadyBound, existing.Tenant)
	}

	// 1. The tenant. A conflict means it already exists, which is the
	//    idempotent outcome, not a failure.
	if _, verr := o.admin.Admin().CreateTenant(ctx, tenant); verr != nil && !errors.Is(verr, client.ErrConflict) {
		return Merchant{}, fmt.Errorf("create tenant %q: %w", tenant, verr)
	}

	// 2. The service account. flexitype returns a token ONCE, at creation, so
	//    a stored token is the only way to reuse an account. When the record
	//    is gone but the account is not, the account is rotated: that is the
	//    only supported way to obtain a working credential for it again.
	token := existing.Token
	if token == "" {
		token, err = o.ensureAccount(ctx, tenant)
		if err != nil {
			return Merchant{}, err
		}
	}

	tenantClient, err := o.newTenantClient(token)
	if err != nil {
		return Merchant{}, fmt.Errorf("build client for tenant %q: %w", tenant, err)
	}

	// 3. The starter schema. Import is idempotent — an object that is already
	//    present is skipped, never duplicated — so applying it again is safe.
	_, err = tenantClient.Schema().ApplyTemplate(ctx, TemplateName)
	if err != nil {
		return Merchant{}, fmt.Errorf("apply template %q to %q: %w", TemplateName, tenant, err)
	}

	// 3b. Make the template's two "active product" rules refuse the write.
	err = enforceActiveProductRules(ctx, tenantClient)
	if err != nil {
		return Merchant{}, fmt.Errorf("enforce active-product rules for %q: %w", tenant, err)
	}

	// 4. The storefront's webhook subscription, inside the merchant's tenant.
	secret := existing.WebhookSecret
	if secret == "" {
		secret = newSecret()
	}
	err = o.ensureSubscription(ctx, tenantClient, tenant, secret)
	if err != nil {
		return Merchant{}, err
	}

	merchant := Merchant{
		ID: in.ID, DisplayName: in.DisplayName, Tenant: tenant,
		Token: token, WebhookSecret: secret,
	}
	err = o.store.Save(ctx, merchant)
	if err != nil {
		return Merchant{}, err
	}

	// 5. Hand the storefront the credential it needs to re-read this
	//    merchant's entities, then project everything that already exists.
	//    A merchant onboarded after its catalogue was imported has no events
	//    to replay, and the subscription only carries what happens next.
	// This merchant's own storefront, and no other.
	storefront, err := o.storefronts.For(tenant)
	if err != nil {
		return Merchant{}, err
	}
	err = storefront.RegisterMerchant(ctx, merchant)
	if err != nil {
		return Merchant{}, err
	}
	projected, err := storefront.Backfill(ctx, tenant)
	if err != nil {
		return Merchant{}, err
	}

	o.log.Info("merchant onboarded", "merchant", merchant.ID, "tenant", tenant, "projected", projected)
	return merchant, nil
}

// ensureAccount returns a usable token for the platform's account in tenant.
func (o *Onboarder) ensureAccount(ctx context.Context, tenant string) (string, error) {
	accounts, err := o.admin.Admin().ListServiceAccounts(ctx, tenant)
	if err != nil {
		return "", fmt.Errorf("list service accounts of %q: %w", tenant, err)
	}
	for _, a := range accounts {
		if a.Name != accountName {
			continue
		}
		// The account exists but this platform has no token for it. A
		// created token is shown once and never again, so rotating is the
		// only way back to a working credential. The old one stops working,
		// which is correct: nothing else holds it.
		rotated, rerr := o.admin.Admin().RotateServiceAccount(ctx, a.ID)
		if rerr != nil {
			return "", fmt.Errorf("rotate service account of %q: %w", tenant, rerr)
		}
		o.log.Info("rotated an existing service account with no stored token", "tenant", tenant)
		return rotated.Token, nil
	}

	created, err := o.admin.Admin().CreateServiceAccount(ctx, client.CreateServiceAccountInput{
		TenantName: tenant,
		Name:       accountName,
		Scopes:     []string{"read", "write"},
	})
	if err != nil {
		return "", fmt.Errorf("create service account in %q: %w", tenant, err)
	}
	return created.Token, nil
}

// ensureSubscription registers, or re-points, the storefront's webhook
// subscription in the merchant's tenant.
func (o *Onboarder) ensureSubscription(ctx context.Context, c *client.Client, tenant, secret string) error {
	storefront, err := o.storefronts.For(tenant)
	if err != nil {
		return err
	}
	hookURL := storefront.HookURL(tenant)
	// The tenant rides in the delivery PATH, so the storefront can pick the
	// right secret with one HMAC verification instead of trying every
	// merchant's. The path is untrusted: it only selects a secret, and the
	// storefront takes the tenant from the signed envelope.
	in := client.SubscriptionInput{
		Name:   subscriptionName,
		URL:    hookURL,
		Secret: secret,
		EventTypes: []string{
			"flexitype.attribute_value.set",
			"flexitype.attribute_value.updated",
			"flexitype.attribute_value.removed",
		},
	}
	existing, err := c.Webhooks().List(ctx)
	if err != nil {
		return fmt.Errorf("list webhook subscriptions of %q: %w", tenant, err)
	}
	for i := range existing {
		sub := &existing[i]
		if sub.Name != subscriptionName {
			continue
		}
		if sub.URL == in.URL {
			return nil // already pointing at this storefront
		}
		// The storefront moved. The subscription is replaced rather than
		// patched: client.WebhooksService.Update sends a `name` field that
		// PATCH /webhook-subscriptions/{id} rejects, so every Update call
		// fails with VALIDATION "invalid request body" (see README, "What the
		// API made awkward"). Replacing loses the delivery history of a
		// subscription that was pointing somewhere else anyway.
		if err := c.Webhooks().Delete(ctx, sub.ID); err != nil {
			return fmt.Errorf("replace webhook subscription of %q: %w", tenant, err)
		}
		break
	}
	if _, err := c.Webhooks().Create(ctx, in); err != nil {
		return fmt.Errorf("create webhook subscription in %q: %w", tenant, err)
	}
	return nil
}

// newSecret mints a webhook signing secret. crypto/rand, because the secret is
// the only thing that tells the storefront a delivery really came from this
// merchant's flexitype.
func newSecret() string {
	buf := make([]byte, 32)
	// crypto/rand.Read never returns an error on any supported platform; it
	// panics internally instead, so the process cannot proceed with a
	// predictable secret.
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// StorefrontClient talks to the storefront's internal API.
type StorefrontClient struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewStorefrontClient builds the internal client.
func NewStorefrontClient(baseURL, token string) *StorefrontClient {
	return &StorefrontClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: 60 * time.Second},
	}
}

// HookURL is where this storefront receives a merchant's deliveries.
//
// It is derived from the storefront's own address rather than configured
// separately: a merchant's webhook goes to that merchant's storefront, and two
// settings that must agree are one more thing to get wrong.
func (s *StorefrontClient) HookURL(tenant string) string {
	return s.baseURL + "/hook/" + tenant
}

// StorefrontDirectory resolves a merchant to its own storefront.
//
// There is one per merchant, so a credential is handed to exactly one service
// and no process holds two. A merchant with no storefront is an onboarding
// error rather than a silent skip: its catalog would never reach a shopper.
type StorefrontDirectory struct {
	// resolve maps a merchant to its storefront. It is a function rather than
	// a map so a deployment can resolve one however it likes — a config map
	// here, service discovery elsewhere.
	resolve func(tenant string) (*StorefrontClient, error)
}

// NewStorefrontDirectory builds the directory from "tenant=url" pairs.
func NewStorefrontDirectory(urls map[string]string, internalToken string) *StorefrontDirectory {
	byTenant := make(map[string]*StorefrontClient, len(urls))
	for tenant, url := range urls {
		byTenant[tenant] = NewStorefrontClient(url, internalToken)
	}
	return &StorefrontDirectory{resolve: func(tenant string) (*StorefrontClient, error) {
		sf, ok := byTenant[tenant]
		if !ok {
			return nil, fmt.Errorf(
				"%w %q: one storefront serves one merchant", errNoStorefront, tenant)
		}
		return sf, nil
	}}
}

// NewStorefrontDirectoryFunc builds a directory over a custom resolver.
func NewStorefrontDirectoryFunc(resolve func(tenant string) (*StorefrontClient, error)) *StorefrontDirectory {
	return &StorefrontDirectory{resolve: resolve}
}

// For returns the storefront serving one merchant.
func (d *StorefrontDirectory) For(tenant string) (*StorefrontClient, error) {
	return d.resolve(tenant)
}

// RegisterMerchant hands the storefront a merchant's credential.
func (s *StorefrontClient) RegisterMerchant(ctx context.Context, m Merchant) error {
	body, err := json.Marshal(map[string]string{
		"display_name":   m.DisplayName,
		"token":          m.Token,
		"webhook_secret": m.WebhookSecret,
	})
	if err != nil {
		return err
	}
	_, err = s.do(ctx, http.MethodPut, "/internal/merchants/"+m.Tenant, body)
	if err != nil {
		return fmt.Errorf("register merchant with the storefront: %w", err)
	}
	return nil
}

// Backfill asks the storefront to project everything a merchant already has,
// and reports how many products it projected.
func (s *StorefrontClient) Backfill(ctx context.Context, tenant string) (int, error) {
	raw, err := s.do(ctx, http.MethodPost, "/internal/merchants/"+tenant+"/backfill", nil)
	if err != nil {
		return 0, fmt.Errorf("backfill %q: %w", tenant, err)
	}
	var out struct {
		Projected int `json:"projected"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, fmt.Errorf("decode backfill result: %w", err)
	}
	return out.Projected, nil
}

func (s *StorefrontClient) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	var req *http.Request
	var err error
	if reader != nil {
		req, err = http.NewRequestWithContext(ctx, method, s.baseURL+path, reader)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, s.baseURL+path, http.NoBody)
	}
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Internal-Token", s.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out := &bytes.Buffer{}
	_, _ = out.ReadFrom(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The response body can echo the request, which carried a token, so
		// only the status is reported.
		return nil, fmt.Errorf("storefront %s %s: %w %d", method, path, errStorefrontStatus, resp.StatusCode)
	}
	return out.Bytes(), nil
}
