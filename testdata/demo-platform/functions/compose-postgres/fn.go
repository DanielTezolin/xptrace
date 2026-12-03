package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/crossplane/function-sdk-go/errors"
	"github.com/crossplane/function-sdk-go/logging"
	fnv1 "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/crossplane/function-sdk-go/request"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/crossplane/function-sdk-go/resource/composed"
	"github.com/crossplane/function-sdk-go/response"
)

// Function compõe um Postgres no RDS e um usuário dentro dele via provider-sql.
//
// Ordem:
//  1. db: RDS Instance (postgres), que grava host/porta/usuário/senha na
//     secret <xr>-db-conn;
//  2. sql-config: ProviderConfig do provider-sql lendo essa secret. Só é
//     criado quando o banco está Ready, senão o provider não conecta;
//  3. app-user: Role (o usuário), que usa o ProviderConfig pelo nome e grava a
//     senha gerada na secret <xr>-app-user.
type Function struct {
	fnv1.UnimplementedFunctionRunnerServiceServer

	log logging.Logger
}

const (
	rdsAPI = "rds.aws.m.upbound.io/v1beta1"
	sqlAPI = "postgresql.sql.m.crossplane.io/v1alpha1"
)

// RunFunction executa a Function.
func (f *Function) RunFunction(_ context.Context, req *fnv1.RunFunctionRequest) (*fnv1.RunFunctionResponse, error) {
	rsp := response.To(req, response.DefaultTTL)

	xr, err := request.GetObservedCompositeResource(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get observed XR"))
		return rsp, nil
	}
	observed, err := request.GetObservedComposedResources(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get observed composed resources"))
		return rsp, nil
	}
	desired, err := request.GetDesiredComposedResources(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get desired composed resources"))
		return rsp, nil
	}

	o := xr.Resource
	name := o.GetName()
	region, _ := o.GetString("spec.region")
	class, _ := o.GetString("spec.instanceClass")
	version, _ := o.GetString("spec.engineVersion")
	storage, _ := o.GetInteger("spec.storageGB")
	user, _ := o.GetString("spec.appUser.name")
	createDB, _ := o.GetBool("spec.appUser.createDb")
	if region == "" {
		region = "us-east-1"
	}
	if class == "" {
		class = "db.t3.micro"
	}
	if version == "" {
		version = "16"
	}
	if storage == 0 {
		storage = 20
	}
	if user == "" {
		user = "app"
	}

	dbSecret := name + "-db-conn"
	pcName := name + "-sql" // nome fixo: o Role referencia o ProviderConfig pelo nome
	var waiting []string

	// 1. Banco.
	if err := add(desired, "db", rdsAPI, "Instance", "", map[string]any{
		"forProvider": map[string]any{
			"region":               region,
			"engine":               "postgres",
			"engineVersion":        version,
			"instanceClass":        class,
			"allocatedStorage":     storage,
			"username":             "postgres",
			"autoGeneratePassword": true,
			"passwordSecretRef":    map[string]any{"name": name + "-db-master", "key": "password"},
			"publiclyAccessible":   false,
			"skipFinalSnapshot":    true,
		},
		"writeConnectionSecretToRef": map[string]any{"name": dbSecret},
	}, resource.ReadyUnspecified); err != nil {
		response.Fatal(rsp, err)
		return rsp, nil
	}

	// 2. ProviderConfig: só depois do banco pronto.
	if !ready(observed, "db") {
		waiting = append(waiting, "sql-config waiting for [db Ready]")
	} else if err := add(desired, "sql-config", sqlAPI, "ProviderConfig", pcName, map[string]any{
		"credentials": map[string]any{
			"source":              "PostgreSQLConnectionSecret",
			"connectionSecretRef": map[string]any{"name": dbSecret},
			// A secret do RDS traz o host em "address"; "endpoint" lá é host:porta.
			"secretKeyMapping": map[string]any{"endpoint": "address"},
		},
		"defaultDatabase": "postgres",
		"sslMode":         "require",
	},
		// ProviderConfig não é um MR: o provider nunca o marca Ready. Sem isso o
		// function-auto-ready deixaria o XR esperando para sempre.
		resource.ReadyTrue); err != nil {
		response.Fatal(rsp, err)
		return rsp, nil
	}

	// 3. Usuário: só depois que o ProviderConfig existe.
	if _, ok := observed["sql-config"]; !ok {
		waiting = append(waiting, "app-user waiting for [sql-config]")
	} else {
		role := map[string]any{
			"forProvider": map[string]any{
				"privileges": map[string]any{"login": true, "createDb": createDB},
			},
			"providerConfigRef":          map[string]any{"name": pcName, "kind": "ProviderConfig"},
			"writeConnectionSecretToRef": map[string]any{"name": name + "-app-user"},
		}
		// O nome do objeto precisa ser um nome Kubernetes válido (orders_app não
		// é); o nome real do usuário no Postgres vai no external-name.
		if err := add(desired, "app-user", sqlAPI, "Role", k8sName(user), role, resource.ReadyUnspecified); err != nil {
			response.Fatal(rsp, err)
			return rsp, nil
		}
		desired["app-user"].Resource.SetAnnotations(map[string]string{"crossplane.io/external-name": user})
	}

	if err := response.SetDesiredComposedResources(rsp, desired); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot set desired composed resources"))
		return rsp, nil
	}

	// Expõe no XR onde encontrar host e credenciais.
	dxr, err := request.GetDesiredCompositeResource(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get desired XR"))
		return rsp, nil
	}
	if addr := observedString(observed, "db", "status.atProvider.address"); addr != "" {
		_ = dxr.Resource.SetValue("status.address", addr)
	}
	if _, ok := observed["app-user"]; ok {
		_ = dxr.Resource.SetValue("status.userSecret", name+"-app-user")
	}
	if err := response.SetDesiredCompositeResource(rsp, dxr); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot set desired XR"))
		return rsp, nil
	}
	// O function-auto-ready só olha os recursos já desejados: com o usuário
	// ainda por criar, o XR ficaria Ready antes de as credenciais existirem.
	if len(waiting) > 0 {
		rsp.GetDesired().GetComposite().Ready = fnv1.Ready_READY_FALSE
	}

	for _, w := range waiting {
		response.Normalf(rsp, "%s", w)
	}
	f.log.Info("Composed PostgresDatabase", "desired", len(desired), "waiting", len(waiting))
	response.ConditionTrue(rsp, "FunctionSuccess", "Success").TargetCompositeAndClaim()
	return rsp, nil
}

// add coloca um recurso no estado desejado. metadataName "" deixa o Crossplane
// gerar o nome.
func add(desired map[resource.Name]*resource.DesiredComposed, name, apiVersion, kind, metadataName string, spec map[string]any, r resource.Ready) error {
	c := composed.New()
	c.SetAPIVersion(apiVersion)
	c.SetKind(kind)
	if metadataName != "" {
		c.SetName(metadataName)
	}
	if err := c.SetValue("spec", spec); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	desired[resource.Name(name)] = &resource.DesiredComposed{Resource: c, Ready: r}
	return nil
}

// k8sName converte um identificador SQL num nome Kubernetes (RFC 1123).
func k8sName(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "_", "-"))
}

// ready indica se um recurso observado tem a condição Ready=True.
func ready(observed map[resource.Name]resource.ObservedComposed, name resource.Name) bool {
	oc, ok := observed[name]
	if !ok {
		return false
	}
	status, _ := oc.Resource.Object["status"].(map[string]any)
	conds, _ := status["conditions"].([]any)
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == "Ready" && m["status"] == "True" {
			return true
		}
	}
	return false
}

func observedString(observed map[resource.Name]resource.ObservedComposed, name resource.Name, path string) string {
	oc, ok := observed[name]
	if !ok {
		return ""
	}
	v, _ := oc.Resource.GetString(path)
	return v
}
