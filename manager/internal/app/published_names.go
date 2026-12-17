package app

import "rcd_manager/internal/domain"

func publishedBrowseName(node domain.CatalogNode) string {
	name := domain.PublishedIdentifier(node.Key)
	if name != node.Key.Identifier || node.BrowseName == "" {
		return name
	}
	return node.BrowseName
}
