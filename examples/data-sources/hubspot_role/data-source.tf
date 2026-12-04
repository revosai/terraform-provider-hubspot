# Look up a role (permission set) by name (or set id instead — exactly one).
data "hubspot_role" "sales_rep" {
  name = "Sales Rep"
}

# Use data.hubspot_role.sales_rep.id as a hubspot_user role_id. Roles with
# requires_billing_write = true carry a paid seat: assigning them needs the
# billing-write scope.
