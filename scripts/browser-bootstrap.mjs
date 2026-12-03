// Derive the endpoint-only first phase from the canonical application template.
// Logical IDs, function package types, roles, URLs and storage remain owned by
// MultiAgentReviewer when the complete application is applied later.
export function bootstrapTemplate(application) {
  const template = structuredClone(application);
  const all = template.Resources;
  const keep = new Set();
  function one(type, predicate) {
    const matches = Object.entries(all).filter(([id, r]) => r.Type === type && predicate(id, r));
    if (matches.length !== 1) throw new Error(`Bootstrap requires exactly one ${type}: found ${matches.length}`);
    keep.add(matches[0][0]);
    return matches[0];
  }
  function ref(value) {
    const id = value?.Ref ?? value?.['Fn::GetAtt']?.[0];
    if (typeof id !== 'string' || !all[id]) throw new Error('Bootstrap resource reference is invalid');
    keep.add(id);
    return id;
  }
  const [table] = one('AWS::DynamoDB::Table', id => /^ManagementAuth[A-F0-9]{8}$/.test(id));
  for (const output of ['ManagementUrl', 'WebhookUrl']) {
    const urlID = ref(template.Outputs[output].Value);
    const fnID = ref(all[urlID].Properties.TargetFunctionArn);
    const fn = all[fnID];
    if (fn.Type !== 'AWS::Lambda::Function' || fn.Properties.PackageType !== 'Image') throw new Error('Bootstrap requires permanent image functions');
    const role = ref(fn.Properties.Role);
    ref(fn.Properties.LoggingConfig.LogGroup);
    const [policyID, policy] = one('AWS::IAM::Policy', (_, r) => !r.Condition && !JSON.stringify(r.Properties?.PolicyDocument ?? {}).includes('"HasLifecycleKey"') && r.Properties.Roles?.some(r => r.Ref === role));
    const management = output === 'ManagementUrl';
    policy.Properties.PolicyDocument.Statement = management ? [
      { Effect: 'Allow', Action: ['ssm:GetParameter', 'ssm:GetParameters'], Resource: [
        { 'Fn::Sub': 'arn:${AWS::Partition}:ssm:${AWS::Region}:${AWS::AccountId}:parameter/multi-agent-reviewer/management/*' },
        { 'Fn::Sub': 'arn:${AWS::Partition}:ssm:${AWS::Region}:${AWS::AccountId}:parameter/multi-agent-reviewer/setup/*' },
        { 'Fn::Sub': 'arn:${AWS::Partition}:ssm:${AWS::Region}:${AWS::AccountId}:parameter/multi-agent-reviewer/github-app/onboarding/*' },
      ] },
      { Effect: 'Allow', Action: 'ssm:PutParameter', Resource: [
        'multi-agent-reviewer/setup/selection', 'multi-agent-reviewer/setup/complete', 'multi-agent-reviewer/setup/build',
        'multi-agent-reviewer/github-app/onboarding/*/result', 'multi-agent-reviewer/github-app/onboarding/*/complete', 'multi-agent-reviewer/github-app/onboarding/*/conversion',
      ].map(path => ({ 'Fn::Sub': `arn:\${AWS::Partition}:ssm:\${AWS::Region}:\${AWS::AccountId}:parameter/${path}` })) },
      { Effect: 'Allow', Action: 'states:StartExecution', Resource: ['MultiAgentReviewerInstaller'].map(name => ({ 'Fn::Sub': `arn:\${AWS::Partition}:states:\${AWS::Region}:\${AWS::AccountId}:stateMachine:${name}` })) },
      { Effect: 'Allow', Action: 'states:ListExecutions', Resource: ['MultiAgentReviewerInstaller'].map(name => ({ 'Fn::Sub': `arn:\${AWS::Partition}:states:\${AWS::Region}:\${AWS::AccountId}:stateMachine:${name}` })) },
      { Effect: 'Allow', Action: 'states:DescribeExecution', Resource: ['MultiAgentReviewerInstaller'].map(name => ({ 'Fn::Sub': `arn:\${AWS::Partition}:states:\${AWS::Region}:\${AWS::AccountId}:execution:${name}:*` })) },
      { Effect: 'Allow', Action: ['dynamodb:GetItem', 'dynamodb:PutItem', 'dynamodb:DeleteItem', 'dynamodb:Query'], Resource: { 'Fn::GetAtt': [table, 'Arn'] } },
    ] : [];
    // Lambda's basic logging policy remains on the same role. A webhook in
    // bootstrap mode has no ability to start reviews or access credentials.
    if (!management) {
      // IAM requires a nonempty policy; deny all runtime orchestration.
      policy.Properties.PolicyDocument.Statement = [{ Effect: 'Deny', Action: ['states:*', 'ssm:*', 's3:*'], Resource: '*' }];
    }
    const logLevel = fn.Properties.Environment?.Variables?.MAR_LOG_LEVEL;
    if (logLevel == null) throw new Error(`Bootstrap requires MAR_LOG_LEVEL on ${fnID}`);
    fn.Properties.Environment = { Variables: {
      ...(management ? { MAR_AUTH_TABLE: { Ref: table }, MAR_GITHUB_APP_ID: { Ref: 'GitHubAppId' }, MAR_GITHUB_INSTALLATION_ID: { Ref: 'GitHubInstallationId' } } : {}),
      MAR_BOOTSTRAP: '1',
      MAR_LOG_LEVEL: logLevel,
    } };
    fn.DependsOn = [role, policyID];
    for (const [id, r] of Object.entries(all)) {
      if (r.Type === 'AWS::Lambda::Permission' && (r.Properties.FunctionUrlAuthType === 'NONE' || r.Properties.InvokedViaFunctionUrl === true) && JSON.stringify(r.Properties.FunctionName).includes(fnID)) keep.add(id);
    }
  }
  one('AWS::SSM::Parameter', (_, r) => r.Properties.Name === '/multi-agent-reviewer/management/outputs');
  template.Resources = Object.fromEntries(Object.entries(all).filter(([id]) => keep.has(id)));
  for (const resource of Object.values(template.Resources)) {
    if (resource.DependsOn) resource.DependsOn = resource.DependsOn.filter(id => keep.has(id));
  }
  template.Outputs = { ReleaseID: template.Outputs.ReleaseID, ManagementAuthTable: template.Outputs.ManagementAuthTable, ManagementUrl: template.Outputs.ManagementUrl, WebhookUrl: template.Outputs.WebhookUrl, InstallPhase: { Value: 'bootstrap' } };
  const visit = value => {
    if (!value || typeof value !== 'object') return;
    const id = value.Ref ?? value['Fn::GetAtt']?.[0];
    if (id && all[id] && !keep.has(id)) throw new Error(`Bootstrap references deferred resource ${id}`);
    // Fn::Sub references are checked separately; they must be pseudo-parameters
    // or declared inputs, never a removed resource.
    if (value['Fn::Sub']) {
      const expr = typeof value['Fn::Sub'] === 'string' ? value['Fn::Sub'] : value['Fn::Sub'][0];
      for (const [, name] of expr.matchAll(/\$\{([^}!]+)\}/g)) {
        const resource = name.split('.')[0];
        if (all[resource] && !keep.has(resource)) throw new Error(`Bootstrap substitution references ${resource}`);
      }
    }
    for (const child of Object.values(value)) visit(child);
  };
  visit(template);
  return template;
}
