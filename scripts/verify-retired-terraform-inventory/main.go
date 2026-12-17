// Command verify-retired-terraform-inventory proves that no Terraform objects
// remain before Flux prunes the retired custom resource definition.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/clientcmd"
)

var terraform = schema.GroupVersionResource{
	Group:    "infra.contrib.fluxcd.io",
	Version:  "v1alpha2",
	Resource: "terraforms",
}

func verifyEmpty(ctx context.Context, client metadata.Interface) error {
	// Omitting the namespace covers the full resource collection. The first
	// object or a continuation token is enough to withhold retirement.
	list, err := client.Resource(terraform).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		return fmt.Errorf("list retired Terraform metadata: %w", err)
	}
	if len(list.Items) != 0 {
		return errors.New("retired Terraform API still holds objects")
	}
	if list.ResourceVersion == "" || list.Continue != "" ||
		(list.RemainingItemCount != nil && *list.RemainingItemCount != 0) {
		return errors.New("retired Terraform inventory is incomplete")
	}
	return nil
}

func main() {
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{},
	).ClientConfig()
	if err != nil {
		log.Fatal(err)
	}
	client, err := metadata.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := verifyEmpty(ctx, client); err != nil {
		log.Fatal(err)
	}
	fmt.Println("Retired Terraform inventory is empty across all namespaces.")
}
