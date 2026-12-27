# frozen_string_literal: true
require 'minitest/autorun'
require 'open3'
require 'yaml'
require 'json'

class Collection < Minitest::Test
  CHART = File.expand_path('..', __dir__)
  NS = 'octogee-openshell-test'

  def render(values, namespace: NS, release: 'fixture', reject: false)
    out, err, status = Open3.capture3('helm', 'template', release, CHART, '-n', namespace, '-f', '-', stdin_data: JSON.generate(values))
    return refute(status.success?, 'accepted invalid settings') if reject
    assert status.success?, err
    out.split(/^---$/).map { |doc| YAML.safe_load(doc, aliases: true) }.compact.to_h { |doc| [doc.fetch('kind'), doc] }
  end

  attr_reader :values

  def setup
    @values = {
      'enabled' => true, 'workerId' => 'west', 'bootId' => '55df2942-6d58-4adc-870b-d893b07821fb',
      'projectId' => 'example-test', 'node' => 'trusted-1', 'poolIP' => '10.1.1.8',
      'meterDigest' => 'a' * 64, 'ownerDigest' => 'b' * 64, 'serverSHA256' => 'c' * 64,
      'credentialSecret' => 'openshell-meter-west-v1',
      'meterClaim' => 'meter-west-boot1', 'ownerClaim' => 'owner-west-boot1'
    }
  end

  def test_closed_inputs
    assert_empty render({}, namespace: 'default')
    render(values, namespace: 'default', reject: true)
    (values.keys - ['enabled']).each { |key| render(values.reject { |k| k == key }, reject: true) }
    {'projectId'=>'example-prod', 'enabled'=>'true', 'poolIP'=>'169.254.169.254', 'meterDigest'=>'latest',
     'ownerClaim'=>values['meterClaim'], 'bootId'=>'auto', 'extraArgs'=>['--execute'], 'poolPort'=>443}.each do |key,value|
      render(values.merge(key=>value), reject: true)
    end
  end

  def test_disable_and_reinstall
    old = render(values)
    assert_empty render(values.merge('enabled'=>false))
    replacement = render(values, release: 'replacement')
    policy = old.fetch('NetworkPolicy')
    labels = replacement.dig('Deployment','spec','template','metadata','labels')
    refute policy.dig('spec','podSelector','matchLabels').all? { |k,v| labels[k]==v }
    refute_equal policy.dig('metadata','name'), replacement.dig('NetworkPolicy','metadata','name')
  end

  def test_replacement_waits_for_authenticated_intake
    pod = render(values).fetch('Deployment').fetch('spec')
    meter = pod.dig('template','spec','containers').find { |c| c['name']=='meter' }
    assert_equal ['/usr/local/bin/openshell-meter','ready'], meter.dig('readinessProbe','exec','command')
    refute_equal 0, pod.fetch('revisionHistoryLimit')
    assert_operator pod.fetch('minReadySeconds'), :>, 0
    assert_equal true, JSON.parse(render(values).dig('ConfigMap','data','meter.json')).dig('observer','readiness')
  end

  def test_private_worker_route
    docs = render(values)
    assert_equal %w[ConfigMap Deployment NetworkPolicy ServiceAccount], docs.keys.sort
    pod = docs.fetch('Deployment').fetch('spec')
    assert_equal 1, pod.fetch('replicas')
    assert_equal 'Recreate', pod.dig('strategy','type')
    labels = pod.dig('template','metadata','labels')
    assert_equal 'true', labels.fetch('openshell.octogee.ai/client')
    policy = docs.fetch('NetworkPolicy').fetch('spec')
    assert_equal [], policy.fetch('ingress')
    assert_equal [ {'to'=>[{'podSelector'=>{'matchLabels'=>{'app.kubernetes.io/name'=>'openshell-pool'}}}],
                    'ports'=>[{'protocol'=>'TCP','port'=>9443}]} ], policy.fetch('egress')
    assert_equal labels.slice(*policy.dig('podSelector','matchLabels').keys), policy.dig('podSelector','matchLabels')
    spec = pod.dig('template','spec')
    assert_equal false, spec.fetch('automountServiceAccountToken')
    assert_equal 'trusted-1', spec.dig('nodeSelector','kubernetes.io/hostname')
    assert_equal [{'ip'=>'10.1.1.8','hostnames'=>['openshell-pool.octogee-openshell-test.svc']}], spec.fetch('hostAliases')
    owner,meter = spec.fetch('containers')
    configs = docs.fetch('ConfigMap').fetch('data').transform_values { |s| JSON.parse(s) }
    source = configs.fetch('owner.json')
    sink = configs.fetch('meter.json')
    assert_equal source.values_at('WorkerID','BootID'), sink.values_at('workerId','bootId')
    assert_equal owner.dig('securityContext','runAsUser'), sink.dig('observer','uid')
    assert_equal meter.dig('securityContext','runAsUser'), source.fetch('MeterUID')
    refute_equal source.fetch('MeterUID'), sink.dig('observer','uid')
    assert_equal source.fetch('Socket'), sink.dig('observer','socket')
    assert_equal true, source.fetch('Enabled')
    volumes=spec.fetch('volumes').to_h { |v| [v.fetch('name'),v] }
    [owner,meter].each do |container|
      assert_equal ['ALL'], container.dig('securityContext','capabilities','drop')
      assert_equal true, container.dig('securityContext','readOnlyRootFilesystem')
      assert_match(/@sha256:[a-f0-9]{64}\z/,container.fetch('image'))
      mounts=container.fetch('volumeMounts').to_h { |m| [m.fetch('mountPath'),m] }
      assert_equal container==meter, mounts.fetch('/run/observer').fetch('readOnly',false)
      assert_equal "#{container['name']}-west-boot1", volumes.fetch(mounts.dig('/state/journal','name')).dig('persistentVolumeClaim','claimName')
      creds=mounts.values.filter_map { |m| volumes.fetch(m.fetch('name')).dig('secret','secretName') }
      assert_equal container==meter ? ['openshell-meter-west-v1'] : [], creds
    end
  end
end
