export const actions = (s: any) => [s.Action].flat();
export function policiesFor(resources: any, role: string) {
  return Object.values(resources)
    .filter(
      (r: any) =>
        ["AWS::IAM::Policy", "AWS::IAM::ManagedPolicy"].includes(r.Type) &&
        r.Properties.Roles?.some((v: any) => v.Ref === role),
    )
    .flatMap((r: any) => r.Properties.PolicyDocument.Statement);
}

// Evaluate the shipped templates, rather than inventing a machine namespace.
// These physical names use the CFN logical-ID naming contract already used by
// the app's completion broker and do not set/replace StateMachineName.
export function literal(v: any, refs: Record<string, string> = {}): any {
  if (Array.isArray(v)) return v.map((child) => literal(child, refs));
  if (v && typeof v === "object") {
    if (v.Ref)
      return (
        refs[v.Ref] ??
        (
          {
            "AWS::Partition": "aws",
            "AWS::Region": "us-east-1",
            "AWS::AccountId": "111122223333",
          } as any
        )[v.Ref] ??
        `${v.Ref}-native`
      );
    if (v["Fn::GetAtt"]) return `reference:${v["Fn::GetAtt"].join(":")}`;
    if (v["Fn::Join"])
      return literal(v["Fn::Join"][1], refs).join(v["Fn::Join"][0]);
    if (v["Fn::Split"])
      return literal(v["Fn::Split"][1], refs).split(v["Fn::Split"][0]);
    if (v["Fn::Select"])
      return literal(v["Fn::Select"][1], refs)[Number(v["Fn::Select"][0])];
    if (v["Fn::If"]) {
      const [cond, whenTrue, whenFalse] = v["Fn::If"];
      const branch = refs[`__cond:${cond}`] === "false" ? whenFalse : whenTrue;
      return literal(branch, refs);
    }
  }
  return v;
}
export const matches = (pattern: string, value: string) =>
  new RegExp(
    "^" +
      pattern
        .split("*")
        .map((p) => p.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"))
        .join(".*") +
      "$",
  ).test(value);
export const permits = (
  statements: any[],
  action: string,
  resource: string,
  context: Record<string, string> = {},
  refs: Record<string, string> = {},
) => {
  const matching = (s: any) =>
    actions(s).some((a: string) => matches(a, action)) &&
    [s.Resource ?? s.NotResource]
      .flat()
      .some((p) => matches(literal(p, refs), resource)) ===
      (s.Resource !== undefined) &&
    Object.entries(s.Condition ?? {}).every(([operator, conditions]) =>
      Object.entries(conditions as Record<string, unknown>).every(
        ([key, expected]) => {
          const value = context[key.replace(/^(?:aws|ec2):ResourceTag\//, "")];
          if (operator === "Null")
            return (value === undefined) === (expected === "true");
          const allowed = [expected].flat().map((item) => literal(item, refs));
          if (operator === "ArnNotEquals") return !allowed.includes(value);
          if (value === undefined) return false;
          if (operator === "Bool")
            return allowed.some((item) => String(item) === value);
          if (operator === "NumericLessThanEquals")
            return allowed.some((item) => Number(value) <= Number(item));
          if (
            ["StringEquals", "ArnEquals", "ForAllValues:StringEquals"].includes(
              operator,
            )
          )
            return allowed.includes(value);
          if (["StringLike", "ArnLike"].includes(operator))
            return allowed.some((pattern) => matches(pattern, value));
          throw new Error(`Unsupported IAM test condition: ${operator}`);
        },
      ),
    );
  return (
    !statements.some((s) => s.Effect === "Deny" && matching(s)) &&
    statements.some((s) => s.Effect === "Allow" && matching(s))
  );
};
