# Admin setup for the load tests on EKS

Run once, by an administrator. It creates:

- **the permission set `WsgwEksTest`**, for one Identity Center user. It can create the test cluster, its network and its
  images, start small EC2 instances, and read prices and quotas. It can't write IAM.
- **the roles** `wsgw-e2e-eks-cluster` and `wsgw-e2e-eks-node`, which the restricted profile assigns to the cluster and its
  nodes
- **a budget alert** at 25%, 50% and 100% of 200 USD a month, for the whole account

None of this costs anything while no cluster is running.

## Applying it

The profile has to be able to administer Identity Center: it is either in the organization's management account, or in the
account that Identity Center was delegated to.

1. Put your values into `my.auto.tfvars`, which git ignores:

   ```
   sso_user_name = "..."
   budget_email  = "..."
   ```

2. Create the roles AWS needs for its own services. They belong to the account and other clusters use them, too, so they are
   not in the Terraform. If one exists already, the command says so, and that's fine.

   ```
   export AWS_PROFILE=<your admin profile>
   aws sso login
   for service in eks eks-nodegroup autoscaling; do
     aws iam create-service-linked-role --aws-service-name $service.amazonaws.com
   done
   ```

3. Review and apply:

   ```
   terraform init
   terraform plan -out admin.tfplan
   terraform apply admin.tfplan
   ```

4. Add the profile to `~/.aws/config`, with the `sso_session` your admin profile has:

   ```
   [profile wsgw-eks-test]
   sso_session = <as in your admin profile>
   sso_account_id = <the account's id>
   sso_role_name = WsgwEksTest
   region = eu-west-1
   ```

5. Check it. The first command has to work, and the second has to be denied:

   ```
   aws --profile wsgw-eks-test eks list-clusters
   aws --profile wsgw-eks-test iam list-users
   ```

`terraform destroy` removes everything again, except the roles of step 2. Delete the cluster first.

## Its limits

- The restricted profile guards against mistakes. While you are signed in, the admin profile works on the same machine, too.
- The instance types in the policy limit only what the profile starts itself, not the size of a node group. The account's
  vCPU quota limits that.
- The alerts come hours late, so they don't replace deleting the cluster.
