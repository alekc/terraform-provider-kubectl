# Data Source: kubectl_file_documents

This provider provides a `data` resource `kubectl_file_documents` to enable ease of splitting multi-document yaml content.

## Example Usage

### Example Usage with for_each

The recommended approach is to use the `manifests` attribute and a `for_each` expression to apply the found manifests.
This ensures that any additional yaml documents or removals do not cause a large amount of terraform changes.

```hcl
data "kubectl_file_documents" "docs" {
    content = file("multi-doc-manifest.yaml")
}

resource "kubectl_manifest" "test" {
    for_each  = data.kubectl_file_documents.docs.manifests
    yaml_body = each.value
}
```

### Example Usage via count

Raw documents can also be accessed via the `documents` attribute.

```hcl
data "kubectl_file_documents" "docs" {
    content = file("multi-doc-manifest.yaml")
}

resource "kubectl_manifest" "test" {
    count     = length(data.kubectl_file_documents.docs.documents)
    yaml_body = element(data.kubectl_file_documents.docs.documents, count.index)
}
```

## Attribute Reference

* `manifests` - Map of YAML documents with key being the document id, and value being the document yaml. Best used with `for_each` expressions.
* `documents` - List of raw YAML documents (string). Best used with `count` expressions.

A document that only provider versions before 3.0.2 accepted, such as one that repeats a mapping key, is still read the way they did (the last value wins) with a warning. `manifests` then holds only the last value. `documents` holds the text as written, which a new or changed `kubectl_manifest` rejects. Once the document is fixed it is parsed as YAML 1.2, where a bare `yes`, `no`, `on` or `off` is a string rather than a boolean.
