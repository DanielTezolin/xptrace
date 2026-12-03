package render

import "testing"

func TestParse(t *testing.T) {
	out, err := parse([]byte(`---
apiVersion: platform.example.org/v1alpha1
kind: AppStack
metadata:
  name: shop
status:
  vpcId: vpc-1
---
apiVersion: ec2.aws.m.upbound.io/v1beta1
kind: VPC
metadata:
  annotations:
    crossplane.io/composition-resource-name: vpc
spec: {}
---
apiVersion: render.crossplane.io/v1beta1
kind: Result
message: 'Pipeline step "compose": subnet-a waiting for [vpc.status.atProvider.id]'
reason: ComposeResources
severity: Normal
`))
	if err != nil {
		t.Fatal(err)
	}
	if out.XR["kind"] != "AppStack" {
		t.Errorf("xr: %v", out.XR)
	}
	if _, ok := out.Composed["vpc"]; !ok || len(out.Composed) != 1 {
		t.Errorf("composed: %v", out.Composed)
	}
	if len(out.Results) != 1 || out.Results[0].Step != "compose" || out.Results[0].Message != "subnet-a waiting for [vpc.status.atProvider.id]" {
		t.Errorf("results: %+v", out.Results)
	}
}
