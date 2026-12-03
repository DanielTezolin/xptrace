package main

import (
	"context"
	"fmt"
	"sort"

	"github.com/crossplane/function-sdk-go/errors"
	"github.com/crossplane/function-sdk-go/logging"
	fnv1 "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/crossplane/function-sdk-go/request"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/crossplane/function-sdk-go/resource/composed"
	"github.com/crossplane/function-sdk-go/response"
)

// Function é a composition function.
type Function struct {
	fnv1.UnimplementedFunctionRunnerServiceServer

	log logging.Logger
}

// params é o subconjunto do spec do AppStack que esta function lê.
type params struct {
	Region       string
	Environment  string
	HA           bool
	DBEnabled    bool
	DBSize       string
	InstanceType string
}

// builder carrega o estado de uma chamada de RunFunction.
type builder struct {
	p        params
	observed map[resource.Name]resource.ObservedComposed
	desired  map[resource.Name]*resource.DesiredComposed
	waiting  []string
}

// observedString lê uma string de um recurso composto observado. Retorna ""
// quando o recurso ou o campo ainda não existe.
func (b *builder) observedString(name resource.Name, path string) string {
	oc, ok := b.observed[name]
	if !ok {
		return ""
	}
	v, err := oc.Resource.GetString(path)
	if err != nil {
		return ""
	}
	return v
}

// need retorna os valores das dependências pedidas, ou false se alguma ainda
// não estiver disponível. As dependências faltantes são registradas para a
// function explicar por que um recurso está sendo segurado.
func (b *builder) need(target string, deps map[string][2]string) (map[string]string, bool) {
	out := map[string]string{}
	var missing []string
	for key, d := range deps {
		v := b.observedString(resource.Name(d[0]), d[1])
		if v == "" {
			missing = append(missing, d[0]+"."+d[1])
			continue
		}
		out[key] = v
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		b.waiting = append(b.waiting, fmt.Sprintf("%s waiting for %v", target, missing))
		return nil, false
	}
	return out, true
}

func (b *builder) add(name, apiVersion, kind string, spec map[string]any) error {
	c := composed.New()
	c.SetAPIVersion(apiVersion)
	c.SetKind(kind)
	if err := c.SetValue("spec", spec); err != nil {
		return err
	}
	b.desired[resource.Name(name)] = &resource.DesiredComposed{Resource: c}
	return nil
}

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
	p := params{}
	p.Region, _ = o.GetString("spec.region")
	p.Environment, _ = o.GetString("spec.environment")
	p.HA, _ = o.GetBool("spec.highAvailability")
	p.DBEnabled, _ = o.GetBool("spec.database.enabled")
	p.DBSize, _ = o.GetString("spec.database.size")
	p.InstanceType, _ = o.GetString("spec.instanceType")
	if p.Region == "" {
		p.Region = "us-east-1"
	}
	if p.InstanceType == "" {
		p.InstanceType = "t3.micro"
	}
	prod := p.Environment == "prod"

	b := &builder{p: p, observed: observed, desired: desired}
	if err := b.compose(prod); err != nil {
		response.Fatal(rsp, err)
		return rsp, nil
	}

	if err := response.SetDesiredComposedResources(rsp, desired); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot set desired composed resources"))
		return rsp, nil
	}

	// Expõe no status do XR o que já se sabe.
	if dxr, err := request.GetDesiredCompositeResource(req); err == nil {
		set := false
		for field, src := range map[string][2]string{
			"status.vpcId":            {"vpc", "status.atProvider.id"},
			"status.databaseEndpoint": {"database", "status.atProvider.address"},
		} {
			if v := b.observedString(resource.Name(src[0]), src[1]); v != "" {
				_ = dxr.Resource.SetValue(field, v)
				set = true
			}
		}
		if set {
			_ = response.SetDesiredCompositeResource(rsp, dxr)
		}
	}

	for _, w := range b.waiting {
		response.Normalf(rsp, "%s", w)
	}
	f.log.Info("Composed AppStack", "desired", len(desired), "waiting", len(b.waiting))
	response.ConditionTrue(rsp, "FunctionSuccess", "Success").TargetCompositeAndClaim()
	return rsp, nil
}

func (b *builder) compose(prod bool) error {
	p := b.p
	const ec2 = "ec2.aws.m.upbound.io/v1beta1"

	// 1. VPC: sempre.
	cidr := "10.0.0.0/16"
	if prod {
		cidr = "10.100.0.0/16"
	}
	if err := b.add("vpc", ec2, "VPC", map[string]any{
		"forProvider": map[string]any{"region": p.Region, "cidrBlock": cidr, "enableDnsHostnames": true},
	}); err != nil {
		return err
	}

	// 2. Subnets e SG: dependem do id do VPC.
	zones := []string{"a"}
	if p.HA {
		zones = append(zones, "b")
	}
	for i, z := range zones {
		name := "subnet-" + z
		// O arn é uma saída computada do provider: só aparece no status.
		if v, ok := b.need(name, map[string][2]string{
			"vpc":    {"vpc", "status.atProvider.id"},
			"vpcArn": {"vpc", "status.atProvider.arn"},
		}); ok {
			if err := b.add(name, ec2, "Subnet", map[string]any{
				"forProvider": map[string]any{
					"region":           p.Region,
					"vpcId":            v["vpc"],
					"availabilityZone": p.Region + z,
					"cidrBlock":        fmt.Sprintf("%s.%d.0/24", cidr[:len(cidr)-7], i+1),
					"tags":             map[string]any{"platform.example.org/vpc-arn": v["vpcArn"]},
				},
			}); err != nil {
				return err
			}
		}
	}
	if v, ok := b.need("security-group", map[string][2]string{"vpc": {"vpc", "status.atProvider.id"}}); ok {
		if err := b.add("security-group", ec2, "SecurityGroup", map[string]any{
			"forProvider": map[string]any{"region": p.Region, "vpcId": v["vpc"], "description": "appstack"},
		}); err != nil {
			return err
		}
	}

	// 3. Instâncias: uma por zona, dependem da subnet e do SG.
	instanceType := p.InstanceType
	if prod {
		instanceType = "m6i.large"
	}
	for _, z := range zones {
		name := "instance-" + z
		v, ok := b.need(name, map[string][2]string{
			"subnet": {"subnet-" + z, "status.atProvider.id"},
			"sg":     {"security-group", "status.atProvider.id"},
		})
		if !ok {
			continue
		}
		if err := b.add(name, ec2, "Instance", map[string]any{
			"forProvider": map[string]any{
				"region":              p.Region,
				"instanceType":        instanceType,
				"subnetId":            v["subnet"],
				"vpcSecurityGroupIds": []any{v["sg"]},
			},
		}); err != nil {
			return err
		}
	}

	// 4. Banco: opcional. O subnet group depende de todas as subnets; o RDS
	// depende do subnet group.
	if p.DBEnabled {
		deps := map[string][2]string{}
		for _, z := range zones {
			deps["subnet-"+z] = [2]string{"subnet-" + z, "status.atProvider.id"}
		}
		if v, ok := b.need("db-subnet-group", deps); ok {
			ids := []any{}
			for _, z := range zones {
				ids = append(ids, v["subnet-"+z])
			}
			if err := b.add("db-subnet-group", "rds.aws.m.upbound.io/v1beta1", "SubnetGroup", map[string]any{
				"forProvider": map[string]any{"region": p.Region, "subnetIds": ids},
			}); err != nil {
				return err
			}
		}
		if v, ok := b.need("database", map[string][2]string{"sng": {"db-subnet-group", "status.atProvider.id"}}); ok {
			class := map[string]string{"small": "db.t3.micro", "medium": "db.t3.medium", "large": "db.r6g.large"}[p.DBSize]
			if class == "" {
				class = "db.t3.micro"
			}
			if err := b.add("database", "rds.aws.m.upbound.io/v1beta1", "Instance", map[string]any{
				"forProvider": map[string]any{
					"region":            p.Region,
					"engine":            "postgres",
					"instanceClass":     class,
					"dbSubnetGroupName": v["sng"],
					"multiAz":           prod || p.HA,
					"allocatedStorage":  20,
				},
			}); err != nil {
				return err
			}
		}
	}

	// 5. Prod: um alarme de CPU por instância (depende do id da instância).
	if prod {
		for _, z := range zones {
			name := "cpu-alarm-" + z
			v, ok := b.need(name, map[string][2]string{"inst": {"instance-" + z, "status.atProvider.id"}})
			if !ok {
				continue
			}
			if err := b.add(name, "cloudwatch.aws.m.upbound.io/v1beta1", "MetricAlarm", map[string]any{
				"forProvider": map[string]any{
					"region":             p.Region,
					"metricName":         "CPUUtilization",
					"namespace":          "AWS/EC2",
					"comparisonOperator": "GreaterThanThreshold",
					"threshold":          80,
					"dimensions":         map[string]any{"InstanceId": v["inst"]},
				},
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
