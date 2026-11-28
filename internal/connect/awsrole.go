package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	awsinv "github.com/nityam02/hermes-cloud-foundation/internal/inventory/aws"
)

// The read-only discovery role is created and kept up to date with direct IAM calls, using the
// operator's own sign-in, only when the operator asks for it on the page. This is the one place the
// UI writes to AWS, and it only ever names RoleName. Discovery itself still runs through the
// read-only guard, as the role.
//
// It does not go through CloudFormation: CloudFormation makes IAM changes with the caller's
// forwarded credentials, and IAM rejects forwarded `aws login` credentials ("The security token
// included in the request is invalid", seen on a real account). Direct IAM calls work, IAM is global
// so there is no region to pick, and the external ID can be read back from the trust policy. The
// CloudFormation template stays available for administrators who prefer it.

// RoleName and RolePolicyName are the role Hermes manages and its inline read-only policy.
const (
	RoleName       = "HermesDiscoveryReadOnly"
	RolePolicyName = "HermesReadOnlyDiscovery"
	// RoleStackName is the CloudFormation stack the template creates, for the do-it-yourself path.
	RoleStackName = "hermes-discovery-role"
)

// Role is the discovery role as it is in the account.
type Role struct {
	RoleARN          string `json:"role_arn"`
	ExternalID       string `json:"external_id,omitempty"`       // from the trust policy's sts:ExternalId condition
	TrustedPrincipal string `json:"trusted_principal,omitempty"` // who may assume it
	Current          bool   `json:"current"`                     // its permissions match this version of Hermes
	Stack            string `json:"stack,omitempty"`             // the CloudFormation stack that created it, if any
}

// RoleAPI is the IAM calls on the discovery role, replaceable in tests.
type RoleAPI interface {
	// Get returns nil when the role does not exist.
	Get(ctx context.Context) (*Role, error)
	Create(ctx context.Context, trust, policy string) error
	SetTrust(ctx context.Context, trust string) error
	SetPolicy(ctx context.Context, policy string) error
	// Delete removes the role's inline policies and then the role.
	Delete(ctx context.Context) error
}

// RoleRequest asks for the role to trust one principal.
type RoleRequest struct {
	Profile    string `json:"profile"`
	Region     string `json:"region"`
	Principal  string `json:"principal"`   // the operator's own ARN (never the root user)
	ExternalID string `json:"external_id"` // used for a new role; an existing role keeps its own
}

// TrustPolicy lets one principal assume the role, only with the external ID.
func TrustPolicy(principal, externalID string) string {
	doc := map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect":    "Allow",
			"Principal": map[string]any{"AWS": principal},
			"Action":    "sts:AssumeRole",
			"Condition": map[string]any{"StringEquals": map[string]any{"sts:ExternalId": externalID}},
		}},
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

// DiscoveryPolicyDocument is the role's inline policy: the read-only allowlist and the explicit deny
// for secret and data reads, generated from the operation registry.
func DiscoveryPolicyDocument() string { return string(awsinv.DiscoveryPolicyJSON()) }

// EnsureRole creates the role, or brings an existing one up to date: it trusts the principal, it has
// an external ID, and its permissions are this version's. It returns the role as it now is.
func EnsureRole(ctx context.Context, api RoleAPI, req RoleRequest, p Progress) (Role, error) {
	if !strings.HasPrefix(req.Principal, "arn:aws") || IsRootARN(req.Principal) {
		return Role{}, errors.New("the role must trust an IAM user, role or SSO identity, not the root user")
	}
	p.Step("find", "running", "Looking for the role "+RoleName+".")
	cur, err := api.Get(ctx)
	if err != nil {
		return Role{}, explainRoleErr(err)
	}
	policy := DiscoveryPolicyDocument()

	if cur == nil {
		ext := req.ExternalID
		if len(ext) < externalIDMin {
			ext = NewExternalID()
		}
		p.Step("find", "done", "No role yet.")
		p.Step("create", "running", "Creating "+RoleName+" with the read-only policy.")
		if err := api.Create(ctx, TrustPolicy(req.Principal, ext), policy); err != nil {
			return Role{}, explainRoleErr(err)
		}
		p.Step("create", "done", "Created.")
	} else {
		p.Step("find", "done", "Found the role from an earlier setup.")
		ext := cur.ExternalID
		if len(ext) < externalIDMin {
			ext = req.ExternalID
			if len(ext) < externalIDMin {
				ext = NewExternalID()
			}
		}
		changedTrust := cur.TrustedPrincipal != req.Principal || cur.ExternalID != ext
		if changedTrust {
			p.Step("trust", "running", "Letting only your sign-in assume the role, with the external ID.")
			if err := api.SetTrust(ctx, TrustPolicy(req.Principal, ext)); err != nil {
				return Role{}, explainRoleErr(err)
			}
			p.Step("trust", "done", "Trust updated.")
		}
		if !cur.Current {
			p.Step("policy", "running", "Updating the read-only permissions.")
			if err := api.SetPolicy(ctx, policy); err != nil {
				return Role{}, explainRoleErr(err)
			}
			p.Step("policy", "done", "Permissions updated.")
		}
		if !changedTrust && cur.Current {
			p.Step("policy", "done", "Already up to date.")
		}
		if cur.Stack != "" && (changedTrust || !cur.Current) {
			p.Step("drift", "warn", "This role was created by the CloudFormation stack "+cur.Stack+". Hermes changed it directly, so that stack will report drift.")
		}
	}
	now, err := api.Get(ctx)
	if err != nil {
		return Role{}, explainRoleErr(err)
	}
	if now == nil || now.RoleARN == "" {
		return Role{}, errors.New("the role was not found after the change; try again in a minute")
	}
	return *now, nil
}

// RemoveRole deletes the role and its inline policies.
func RemoveRole(ctx context.Context, api RoleAPI, p Progress) error {
	cur, err := api.Get(ctx)
	if err != nil {
		return explainRoleErr(err)
	}
	if cur == nil {
		p.Step("delete", "done", "There is no Hermes role in this account.")
		return nil
	}
	p.Step("delete", "running", "Deleting "+RoleName+".")
	if err := api.Delete(ctx); err != nil {
		return explainRoleErr(err)
	}
	detail := "Deleted."
	if cur.Stack != "" {
		detail += " The CloudFormation stack " + cur.Stack + " that created it has nothing left to manage; you can delete it in the console."
	}
	p.Step("delete", "done", detail)
	return nil
}

// WaitUsable waits until AWS lets the operator assume a new or changed role: IAM changes take a few
// seconds to reach STS everywhere.
func WaitUsable(ctx context.Context, req AWSRequest, p Progress, assume func(context.Context, AWSRequest) error, tries int, delay time.Duration) error {
	p.Step("ready", "running", "Waiting for AWS to make the role usable.")
	var err error
	for i := 0; i < tries; i++ {
		if err = assume(ctx, req); err == nil {
			p.Step("ready", "done", "You can assume the role.")
			return nil
		}
		if !strings.Contains(err.Error(), "AccessDenied") && !strings.Contains(err.Error(), "not authorized") {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	title, fix := classifyAWS(err, req, "")
	return fmt.Errorf("%s %s", title, fix)
}

// AssumeRole gets credentials for the discovery role once, to prove it can be used.
func AssumeRole(ctx context.Context, req AWSRequest) error {
	cfg, err := awsinv.NewSession(ctx, awsinv.SessionOptions{Profile: req.Profile, Region: firstNonEmpty(req.Region, "us-east-1"), RoleARN: req.RoleARN, ExternalID: req.ExternalID})
	if err != nil {
		return err
	}
	_, err = cfg.Credentials.Retrieve(ctx)
	return err
}

// ErrSetupDenied means the operator's sign-in may not read or change the discovery role.
var ErrSetupDenied = errors.New("your sign-in is not allowed to manage the Hermes role in this account. An administrator can attach the setup policy below to your sign-in, or you can create the role yourself")

func explainRoleErr(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "AccessDenied") || strings.Contains(msg, "not authorized"):
		return ErrSetupDenied
	case strings.Contains(msg, "ExpiredToken") || strings.Contains(msg, "failed to refresh cached credentials") || strings.Contains(msg, "login token") || strings.Contains(msg, "login session"):
		return errors.New("your AWS sign-in has expired. Sign in again, then try again")
	}
	return fmt.Errorf("IAM: %s", truncate(msg, 300))
}

// SetupPolicy is the least privilege an operator needs to create, update and remove the role from
// the page: IAM on that one role.
func SetupPolicy(account string) []byte {
	if account == "" {
		account = "*"
	}
	doc := map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{"Sid": "HermesRole", "Effect": "Allow",
				"Action": []string{"iam:GetRole", "iam:CreateRole", "iam:DeleteRole", "iam:TagRole", "iam:UpdateAssumeRolePolicy",
					"iam:GetRolePolicy", "iam:PutRolePolicy", "iam:DeleteRolePolicy", "iam:ListRolePolicies", "iam:ListAttachedRolePolicies"},
				"Resource": "arn:aws:iam::" + account + ":role/" + RoleName},
		},
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	return b
}

// iamRole is the real RoleAPI: IAM with the operator's own sign-in. It is not the guarded discovery
// client, and it only ever names RoleName.
type iamRole struct{ c *iam.Client }

// NewRoleAPI returns the IAM calls for the discovery role.
func NewRoleAPI(ctx context.Context, profile, region string) (RoleAPI, error) {
	opts := []func(*config.LoadOptions) error{config.WithRegion(firstNonEmpty(region, "us-east-1"))}
	if profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &iamRole{c: iam.NewFromConfig(cfg)}, nil
}

func notFound(err error) bool {
	var nf *iamtypes.NoSuchEntityException
	return errors.As(err, &nf)
}

func (r *iamRole) Get(ctx context.Context) (*Role, error) {
	out, err := r.c.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(RoleName)})
	if notFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	role := &Role{RoleARN: aws.ToString(out.Role.Arn)}
	role.TrustedPrincipal, role.ExternalID = ParseTrust(aws.ToString(out.Role.AssumeRolePolicyDocument))
	for _, t := range out.Role.Tags {
		if aws.ToString(t.Key) == "aws:cloudformation:stack-name" {
			role.Stack = aws.ToString(t.Value)
		}
	}
	pol, err := r.c.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: aws.String(RoleName), PolicyName: aws.String(RolePolicyName)})
	switch {
	case notFound(err):
	case err != nil:
		return nil, err
	default:
		role.Current = SamePolicy(aws.ToString(pol.PolicyDocument), DiscoveryPolicyDocument())
	}
	return role, nil
}

var roleTags = []iamtypes.Tag{{Key: aws.String("hermes-managed-by"), Value: aws.String("hermes")}, {Key: aws.String("hermes-component"), Value: aws.String("discovery")}}

func (r *iamRole) Create(ctx context.Context, trust, policy string) error {
	_, err := r.c.CreateRole(ctx, &iam.CreateRoleInput{
		RoleName: aws.String(RoleName), AssumeRolePolicyDocument: aws.String(trust),
		Description:        aws.String("Hermes read-only discovery (agentless, no secret values, no data reads)"),
		MaxSessionDuration: aws.Int32(3600), Tags: roleTags,
	})
	if err != nil {
		return err
	}
	return r.SetPolicy(ctx, policy)
}

func (r *iamRole) SetTrust(ctx context.Context, trust string) error {
	_, err := r.c.UpdateAssumeRolePolicy(ctx, &iam.UpdateAssumeRolePolicyInput{RoleName: aws.String(RoleName), PolicyDocument: aws.String(trust)})
	return err
}

func (r *iamRole) SetPolicy(ctx context.Context, policy string) error {
	_, err := r.c.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: aws.String(RoleName), PolicyName: aws.String(RolePolicyName), PolicyDocument: aws.String(policy)})
	return err
}

func (r *iamRole) Delete(ctx context.Context) error {
	att, err := r.c.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(RoleName)})
	if err != nil {
		return err
	}
	if len(att.AttachedPolicies) > 0 {
		return fmt.Errorf("the role has %d managed policies attached that Hermes did not add; detach them first", len(att.AttachedPolicies))
	}
	pols, err := r.c.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: aws.String(RoleName)})
	if err != nil {
		return err
	}
	for _, name := range pols.PolicyNames {
		if _, err := r.c.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(RoleName), PolicyName: aws.String(name)}); err != nil {
			return err
		}
	}
	_, err = r.c.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(RoleName)})
	return err
}

// ParseTrust reads the trusted principal and the sts:ExternalId from a trust policy (IAM returns it
// URL-encoded). It returns the first principal and external ID it finds.
func ParseTrust(doc string) (principal, externalID string) {
	if d, err := url.PathUnescape(doc); err == nil {
		doc = d
	}
	var p struct {
		Statement []struct {
			Effect    string
			Principal struct{ AWS any }
			Condition map[string]map[string]any
		}
	}
	if json.Unmarshal([]byte(doc), &p) != nil {
		return "", ""
	}
	first := func(v any) string {
		switch t := v.(type) {
		case string:
			return t
		case []any:
			if len(t) > 0 {
				s, _ := t[0].(string)
				return s
			}
		}
		return ""
	}
	for _, st := range p.Statement {
		if st.Effect != "Allow" {
			continue
		}
		if principal == "" {
			principal = first(st.Principal.AWS)
		}
		if externalID == "" {
			externalID = first(st.Condition["StringEquals"]["sts:ExternalId"])
		}
	}
	return principal, externalID
}

// SamePolicy compares two policy documents by meaning, not by formatting (IAM returns them
// URL-encoded and may change whitespace).
func SamePolicy(a, b string) bool {
	if d, err := url.PathUnescape(a); err == nil {
		a = d
	}
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// FindRole reports the discovery role, or nil when there is none. IAM is global, so the region only
// picks the endpoint.
func FindRole(ctx context.Context, profile, region string) (*Role, error) {
	api, err := NewRoleAPI(ctx, profile, region)
	if err != nil {
		return nil, err
	}
	r, err := api.Get(ctx)
	if err != nil {
		return nil, explainRoleErr(err)
	}
	return r, nil
}
