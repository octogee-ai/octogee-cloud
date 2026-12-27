# frozen_string_literal: true
require 'json'
require 'open3'
require 'yaml'
require 'minitest/autorun'

class PoolChart < Minitest::Test
  NS = 'octogee-openshell-test'
  ROOT = File.expand_path('..', __dir__)

  attr_reader :fixture

  def setup
    @fixture = {
      'enabled' => true, 'projectId' => 'example-test', 'databasePrivateIP' => '10.89.1.8',
      'image' => "us-central1-docker.pkg.dev/example-test/octogee/pool@sha256:#{'a' * 64}",
      'databaseSecret' => 'pool-url', 'serverTLSSecret' => 'pool-server', 'serverCASecret' => 'pool-roots', 'clientCASecret' => 'pool-clients',
      'clients' => [
        {'role' => 'controller', 'sha256' => 'b' * 64},
        {'role' => 'fleet', 'sha256' => '3' * 64},
        {'role' => 'verifier', 'sha256' => 'c' * 64},
        {'role' => 'worker', 'workerId' => 'west', 'sha256' => 'd' * 64},
        {'role' => 'reporter', 'tenantId' => 'owner', 'sha256' => 'e' * 64}
      ],
      'workers' => {}, 'routeAuth' => {}
    }
    %w[east west].each_with_index do |id,i|
      fixture['workers'][id] = {'realm' => "test-#{id}", 'address' => "10.128.0.#{i+2}"}
      fixture['routeAuth'][id] = {'secretName' => "admin-#{id}", 'adminSubject' => "cleaner-#{id}",
        'adminSHA256' => (i+1).to_s*64,
        'identityProvider' => 'mtls', 'adminRole' => 'admin', 'sentinelName' => 'inventory-marker', 'sentinelId' => "marker-#{i}"}
    end
  end

  def render(values = fixture, namespace: NS, version: '1.34.1', reject: false, upgrade: false)
    out, err, status = Open3.capture3('helm', 'template', 'fixture', ROOT, '-n', namespace,
      '--kube-version', version, '-f', '-', *(upgrade ? ['--is-upgrade'] : []), stdin_data: JSON.generate(values))
    return refute(status.success?, 'accepted invalid configuration') if reject
    assert status.success?, err
    out.split(/^---$/).map { |doc| YAML.safe_load(doc, aliases: true) }.compact.to_h { |doc| [doc.fetch('kind'), doc] }
  end

  def test_project_rollover_preserves_old_account
    old = render.fetch('ServiceAccount')
    other = render(fixture.merge('projectId' => 'second-test', 'image' => fixture['image'].sub('example-test','second-test')), upgrade: true)
    assert_equal 'keep', old.dig('metadata','annotations','helm.sh/resource-policy')
    refute_equal old.dig('metadata','name'), other.dig('ServiceAccount','metadata','name')
    assert_equal other.dig('ServiceAccount','metadata','name'), other.dig('Deployment','spec','template','spec','serviceAccountName')
  end

  def test_controller_allocation_meter_requires_explicit_opt_in
    read = ->(values) { JSON.parse(render(values).fetch('ConfigMap').dig('data','pool.json')) }
    assert_equal false, read.call(fixture).fetch('observeAllocations')
    assert_equal true, read.call(fixture.merge('observeAllocations' => true)).fetch('observeAllocations')
    render(fixture.merge('observeAllocations' => 'true'), reject: true)
  end

  def test_trusted_assignment_is_separate_from_workspace_only_mode
    fixture['workers'].delete('east')
    fixture['routeAuth'].delete('east')
    fixture['observeAllocations'] = true
    base = render
    refute base['ConfigMap']['data'].key?('meter.json')
    refute JSON.parse(base['ConfigMap']['data']['pool.json']).key?('trustedRuntime')
    runtime = fixture['trustedRuntime'] = {
      'enabled'=>true, 'workerId'=>'west', 'bootId'=>'34c35dbf-cab4-47be-8812-c94c15067dd3',
      'node'=>'worker-node', 'ownerClaim'=>'owner-west', 'meterClaim'=>'meter-west',
      'credentialSecret'=>'worker-v1', 'meterDigest'=>'f'*64, 'serverSHA256'=>'0'*64
    }
    delivery = render
    File.write(ENV.fetch('POOL_FIXTURE_PATH') + '.delivery', JSON.generate(delivery['ConfigMap']['data'])) if ENV['POOL_FIXTURE_PATH']
    refute JSON.parse(delivery['ConfigMap']['data']['pool.json'])['trustedRuntime'].key?('assignment')
    runtime['assignment'] = {
      'placementId'=>'p1', 'workspaceId'=>'w1', 'tenantId'=>'owner', 'builderId'=>'b1',
      'epoch'=>1, 'workloadId'=>'audit', 'sessionId'=>'check-1'
    }
    docs = render
    assert_equal base['NetworkPolicy'], docs['NetworkPolicy']
    refute_equal delivery['ConfigMap']['metadata']['name'], docs['ConfigMap']['metadata']['name']
    data = docs['ConfigMap']['data']
    cfg = JSON.parse(data.fetch('pool.json'))
    assert_equal runtime.slice('workerId','bootId','assignment'), cfg['trustedRuntime']
    meter = JSON.parse(data.fetch('meter.json'))
    assert_equal 'west', meter['workerId']
    assert_equal runtime['bootId'], meter['bootId']
    pod = docs['Deployment'].dig('spec','template','spec')
    # Autopilot accepts workload separation with a matching custom
    # selector and Equal/NoSchedule toleration, not a hostname selector.
    assert_equal({'openshell-audit'=>'example-test-west'}, pod['nodeSelector'])
    assert_equal [{'key'=>'openshell-audit','value'=>'example-test-west',
                   'operator'=>'Equal','effect'=>'NoSchedule'}], pod['tolerations']
    refute base['Deployment'].dig('spec','template','spec').key?('tolerations')
    identities = pod['containers'].first.fetch('env').to_h { |v| [v['name'], v] }
    assert_equal 'spec.nodeName', identities.dig('POD_NODE','valueFrom','fieldRef','fieldPath')
    assert_equal 'worker-node', identities.dig('EXPECTED_NODE','value')
    assert_equal 'OnRootMismatch', pod.dig('securityContext','fsGroupChangePolicy')
    owner = pod.fetch('containers').first
    assert_equal 'controller', owner.fetch('name')
    assert_equal delivery.dig('Deployment','spec','template','spec','initContainers'), pod.fetch('initContainers')
    proxy, sidecar = pod.fetch('initContainers')
    assert_equal %w[cloud-sql-proxy meter], pod.fetch('initContainers').map { |c| c.fetch('name') }
    assert_equal '/cloud-sql-proxy', proxy.dig('startupProbe','exec','command',0)
    assert_equal 'Always', sidecar['restartPolicy']
    # Only the controller can create the observer socket. Kubelet must
    # start it while the meter is running but still waiting for that socket.
    refute sidecar.key?('startupProbe')
    assert_equal %w[/usr/local/bin/openshell-meter ready], sidecar.dig('readinessProbe','exec','command')
    assert_equal 59244, owner.dig('securityContext','runAsUser')
    assert_equal 65532, sidecar.dig('securityContext','runAsUser')
    assert_equal 59244, meter.dig('observer','uid')
    assert_equal true, meter.dig('observer','sidecar')
    mounts = ->(c) { c.fetch('volumeMounts').to_h { |m| [m.fetch('mountPath'), m] } }
    source, sink = mounts.call(owner), mounts.call(sidecar)
    assert_equal %w[/etc/identity /etc/meter /run/meter-ready /run/observer /state/journal], sink.keys.sort
    assert sink['/run/observer']['readOnly']
    assert_equal source['/run/observer']['name'], sink['/run/observer']['name']
    refute_equal source['/state/journal']['name'], sink['/state/journal']['name']
    refute source.values.any? { |m| m['name'] == sink['/etc/identity']['name'] }
    render(fixture.merge('observeAllocations'=>false), reject: true)
    %w[workerId node meterDigest credentialSecret bootId enabled].each do |key|
      render(fixture.merge('trustedRuntime'=>runtime.except(key)), reject: true)
    end
    [{'enabled'=>false}, {'workerId'=>'east'}, {'meterClaim'=>'owner-west'},
     {'credentialSecret'=>'pool-url'}, {'credentialSecret'=>'admin-west'}, {'meterDigest'=>'a'*64},
     {'assignment'=>runtime['assignment'].merge('tenantId'=>'elsewhere')},
     {'assignment'=>runtime['assignment'].merge('command'=>'no')},
     {'assignment'=>runtime['assignment'].merge('epoch'=>0)}].each do |change|
      render(fixture.merge('trustedRuntime'=>runtime.merge(change)), reject: true)
    end
    render(fixture.merge('clients'=>fixture['clients'].reject { |p| p['role']=='worker' }), reject: true)
    duplicate = {'role'=>'worker', 'workerId'=>'west', 'sha256'=>'7'*64}
    render(fixture.merge('clients'=>fixture['clients']+[duplicate]), reject: true)
  end

  def test_enabled_lint
    out, err, status = Open3.capture3('helm','lint','--strict',ROOT,'--namespace',NS,'--kube-version','1.36.6','-f','-',
      stdin_data: JSON.generate(fixture))
    assert status.success?, out+err
  end

  def test_no_resources_until_configured
    assert_empty render({}, namespace: 'default')
    render({'enabled' => true}, reject: true)
    render(namespace: 'default', reject: true)
    render(version: '1.29.0', reject: true)
    %w[controller verifier].each do |role|
      clients = fixture['clients'].reject { |p| p['role'] == role }
      render(fixture.merge('clients' => clients), reject: true)
    end
    %w[projectId databasePrivateIP databaseSecret serverTLSSecret serverCASecret clientCASecret image clients workers routeAuth].each do |k|
      render(fixture.reject { |key,_| key == k }, reject: true)
    end
  end

  def test_digest_pinned_image_components
    %w[repo/pool/ repo/a//pool repo/./pool repo/pool. repo/-pool invalid_repo/pool repo-/pool repo/a___b repo/a..b].each do |path|
      render(fixture.merge('image' => fixture['image'].sub('octogee/pool',path)), reject: true)
    end
    render(fixture.merge('image' => fixture['image'].sub('octogee/pool','repo/' + 'a'*256)), reject: true)
    render(fixture.merge('image' => fixture['image'].sub('octogee/pool','repo/team-a/pool_v1.2')))
  end

  def test_rejects_matching_production_project_and_image
    render(fixture.merge('projectId' => 'example-prod',
                         'image' => fixture['image'].sub('example-test', 'example-prod')), reject: true)
  end

  def test_closed_inputs
    [
      ['enabled','false'], ['projectId','example-prod'], ['projectId','other-test'], ['image','registry/image:latest'],
      ['databasePrivateIP','35.0.0.1'], ['databasePrivateIP','10.128.0.110'],
      ['workers','east','address','10.128.16.2'], ['workers','east','address','10.128.15.254'],
      ['workers','east','address','10.128.0.1'], ['workers','east','address','10.128.1.012'],
      ['image', fixture['image'].sub('example-test', 'example-prod')], ['workers','east','address','169.254.169.254'],
      ['workers','east','address','10.128.0.256'], ['workers','east','address','10.128.0.3'],
      ['workers','east','address','10.89.1.8'], ['workers','east','realm','test-west'],
      ['routeAuth','east','sentinelName','default'], ['routeAuth','west','sentinelId',''],
      ['routeAuth','east','secretName','admin-west'], ['routeAuth','east','adminSHA256','2'*64],
      ['routeAuth','west','adminSHA256','b'*64], ['routeAuth','west','adminSHA256','invalid'], ['clients',1,'sha256','b' * 64],
      ['clients',0,'role','gateway'], ['clients',2,'workerId','missing'],
      ['clients',3,'tenantId',''], ['routeAuth','east','tls.key','forbidden'], ['exec',true]
    ].each do |*keys, field, value|
      config = JSON.parse(JSON.generate(fixture))
      keys.reduce(config) { |obj,key| obj.fetch(key) }[field] = value
      render(config, reject: true)
    end
    ['1west', 'a' * 21].each do |invalid_worker_id|
      render({'enabled' => false, 'clients' => [{'role' => 'worker', 'workerId' => invalid_worker_id, 'sha256' => 'd' * 64}]}, reject: true)
    end
  end

  def test_controller_uses_only_scoped_secrets_and_unix_socket
    docs = render
    assert_equal %w[ConfigMap Deployment NetworkPolicy Service ServiceAccount], docs.keys.sort
    docs.each_value { |d| assert_equal NS, d.dig('metadata','namespace') }
    pod = docs.fetch('Deployment').dig('spec','template','spec')
    assert_equal "openshell-pool@#{fixture.fetch('projectId')}.iam.gserviceaccount.com", docs.fetch('ServiceAccount').dig('metadata','annotations','iam.gke.io/gcp-service-account')
    assert_equal docs.fetch('ServiceAccount').dig('metadata','name'), pod.fetch('serviceAccountName')
    assert_equal false, pod.fetch('automountServiceAccountToken')
    assert_equal false, pod.fetch('hostPID')
    assert_equal false, pod.fetch('shareProcessNamespace')
    refute pod.fetch('containers').first.key?('command')
    assert_equal 1, pod.fetch('containers').size
    app = pod.fetch('containers').first
    sidecar = pod.fetch('initContainers').fetch(0)
    assert_equal 'Always', sidecar.fetch('restartPolicy')
    assert_includes sidecar.fetch('args'), '--private-ip'
    assert_includes sidecar.fetch('args'), '--unix-socket=/cloudsql'
    assert_includes sidecar.fetch('args'), '--http-address=127.0.0.1'
    assert_includes sidecar.fetch('args'), '--run-connection-test'
    assert_equal ['/cloud-sql-proxy', 'wait', '--http-address=127.0.0.1', '--http-port=9090', '--max=2s'],sidecar.dig('startupProbe','exec','command')
    assert_includes sidecar.fetch('args'), '--http-port=9090'
    assert_equal [{'name'=>'GCE_METADATA_HOST','value'=>'169.254.169.254'}],sidecar.fetch('env')
    assert_includes sidecar.fetch('args'), 'example-test:us-central1:octogee-platform-test'
    assert_equal ['/cloudsql'], sidecar.fetch('volumeMounts').map { |m| m.fetch('mountPath') }
    [app,sidecar].each do |container|
      assert_match(/@sha256:[a-f0-9]{64}$/,container.fetch('image'))
      assert container.dig('securityContext','readOnlyRootFilesystem')
      refute container.dig('securityContext','allowPrivilegeEscalation')
      assert_equal ['ALL'],container.dig('securityContext','capabilities','drop')
      %w[requests limits].each { |k| assert_equal %w[cpu ephemeral-storage memory],container.dig('resources',k).keys.sort }
    end
    %w[startupProbe readinessProbe].each do |probe|
      assert_equal ['/usr/local/bin/openshell-pool','ready'],app.dig(probe,'exec','command')
      assert_operator app.dig(probe,'timeoutSeconds'), :>=,4
    end
    assert_equal 'status.podIP', app.fetch('env').find { |e| e['name'] == 'POD_IP' }.dig('valueFrom','fieldRef','fieldPath')
    cfg = JSON.parse(docs.fetch('ConfigMap').dig('data','pool.json'))
    if ENV['POOL_FIXTURE_PATH']
      File.write(ENV.fetch('POOL_FIXTURE_PATH'), JSON.generate(cfg))
    end
    assert_equal '${POD_IP}:9443',cfg['listen']
    assert_equal 'test',cfg['environment']
    assert_equal fixture['projectId'],cfg['projectId']
    assert_equal fixture['clients'],cfg['clients']
    assert_equal ['/etc/pool/config/pool.json'], app['args']
    assert_equal 'RuntimeDefault',pod.dig('securityContext','seccompProfile','type')
    assert_equal 65532,pod.dig('securityContext','runAsUser')
    paths = app.fetch('volumeMounts').to_h { |m| [m['mountPath'],m] }
    volumes = pod.fetch('volumes').to_h { |v| [v['name'],v] }
    {'databaseURLFile'=>'pool-url','clientCA'=>'pool-clients','serverCert'=>'pool-server','serverKey'=>'pool-server','serverCA'=>'pool-roots'}.each do |key,secret|
      path = cfg.fetch(key)
      mount = paths.fetch(File.dirname(path))
      assert mount['readOnly']
      source = volumes.fetch(mount['name']).fetch('secret')
      assert_equal secret,source['secretName']
      assert_includes source['items'].map { |entry| entry.fetch('path') },File.basename(path)
    end
    fixture['workers'].each do |id,w|
      assert_equal fixture['routeAuth'][id]['adminSHA256'], cfg.fetch('adminPins').fetch(id)
      c = cfg.fetch('routes').fetch(id)
      assert_equal "https://#{w['address']}:17670",c.fetch('Endpoint')
      assert_equal w['realm'],c['Realm']
      assert_equal '/usr/local/bin/openshell', c['Binary']
      root = c.fetch('ClientTLSDir') + '/openshell'
      mount = paths.fetch("#{root}/gateways/#{c.fetch('Gateway')}/mtls")
      assert mount.fetch('readOnly')
      assert_equal %w[admin-ca.crt ca.crt tls.crt tls.key], volumes.fetch(mount['name']).dig('secret','items').map { |entry| entry['path'] }.sort
      assert_equal "admin-#{id}",volumes.fetch(mount['name']).dig('secret','secretName')
      assert volumes.fetch(paths.fetch("#{root}/known_hosts")['name']).dig('emptyDir','sizeLimit')
    end
  end

  def test_one_controller_with_immutable_versioned_config
    original = JSON.parse(JSON.generate(fixture))
    before = render
    fixture['clients'].first['sha256'] = 'f' * 64
    fixture['serverTLSSecret'] = 'pool-server-v2'
    fixture['image'] = fixture['image'].sub('a'*64,'9'*64)
    after = render(upgrade: true)
    # Helm replays the stored manifest. Require that the old inputs still
    # reproduce it and every revision supplies its own immutable config.
    restored = render(original, upgrade: true)
    assert_equal before, restored
    names = [before,after,restored].map do |docs|
      deploy = docs.fetch('Deployment')
      assert_equal 1,deploy.dig('spec','replicas')
      assert_equal 'Recreate',deploy.dig('spec','strategy','type')
      assert_equal 0,deploy.dig('spec','revisionHistoryLimit')
      cfg = docs.fetch('ConfigMap')
      assert_equal true,cfg['immutable']
      ref = deploy.dig('spec','template','spec','volumes').find { |v| v['name'] == 'config' }
      name = cfg.dig('metadata','name')
      assert_equal name,ref.dig('configMap','name')
      name
    end
    refute_equal names[0], names[1]
    assert_equal names[0], names[2]
    restored_pod = restored.fetch('Deployment').dig('spec','template','spec')
    assert_equal original['image'], restored_pod.fetch('containers').first['image']
    secrets = restored_pod.fetch('volumes').map { |v| v.dig('secret','secretName') }.compact
    assert_includes secrets, original['serverTLSSecret']
    refute_includes secrets, fixture['serverTLSSecret']
    assert_equal after.fetch('Service'),before.fetch('Service')
  end

  def test_draining_worker_policy_survives_upgrade
    original = JSON.parse(JSON.generate(fixture))
    before = render
    fixture['workers']['east']['address'] = '10.128.0.9'
    after = render(upgrade: true)
    policies = [before,after].map do |docs|
      policy = docs.fetch('NetworkPolicy')
      assert_equal 'keep',policy.dig('metadata','annotations','helm.sh/resource-policy')
      labels = docs.fetch('Deployment').dig('spec','template','metadata','labels')
      assert_equal labels,policy.dig('spec','podSelector','matchLabels')
      assert_equal policy.dig('metadata','name'),labels.fetch('openshell.octogee.ai/network')
      rule = policy.dig('spec','egress').find { |r| r.dig('ports',0,'port') == 17670 }
      rule.fetch('to').map { |peer| peer.dig('ipBlock','cidr') }.sort
    end
    refute_equal before.dig('NetworkPolicy','metadata','name'),after.dig('NetworkPolicy','metadata','name')
    assert_equal %w[10.128.0.2/32 10.128.0.3/32],policies.first
    assert_equal %w[10.128.0.3/32 10.128.0.9/32],policies.last
    # Deployment admission may fail after both policies have been applied.
    # The previous release must still select exactly its retained policy.
    retained = [before, after].map { |r| r.fetch('NetworkPolicy') }
    target = render(original, upgrade: true)
    labels = target.dig('Deployment','spec','template','metadata','labels')
    selected = retained.select { |p| p.dig('spec','podSelector','matchLabels') <= labels }
    assert_equal [target.fetch('NetworkPolicy')], selected
    assert_equal before.fetch('ConfigMap'), target.fetch('ConfigMap')
  end

  def test_no_gateway_or_public_service
    docs = render
    service = docs.fetch('Service').fetch('spec')
    assert_equal 'ClusterIP',service['type']
    assert_equal [9443],service['ports'].map { |p| p.fetch('port') }
    policy = docs.fetch('NetworkPolicy').fetch('spec')
    assert_equal docs.fetch('Deployment').dig('spec','template','metadata','labels'), policy.dig('podSelector','matchLabels')
    client = {'podSelector'=>{'matchLabels'=>{'openshell.octogee.ai/client'=>'true'}}}
    assert_equal [{'from'=>[client], 'ports'=>[{'protocol'=>'TCP','port'=>9443}]}],policy.fetch('ingress')
    pairs = policy.fetch('egress').flat_map do |rule|
      rule.fetch('ports').product(rule.fetch('to')).map { |port,peer| [port.fetch('port'),peer.dig('ipBlock','cidr')] }
    end
    assert_equal [[80,'169.254.169.254/32'],[443,'199.36.153.4/30'],[3307,'10.89.1.8/32'],
      [8080,'169.254.169.254/32'],[17670,'10.128.0.2/32'],[17670,'10.128.0.3/32']],pairs.sort
    aliases = docs.fetch('Deployment').dig('spec','template','spec','hostAliases')
    assert_equal (4..7).map { |i| "199.36.153.#{i}" }, aliases.map { |entry| entry['ip'] }
    assert_equal ['sqladmin.googleapis.com'],aliases.flat_map { |entry| entry['hostnames'] }.uniq
  end
end
