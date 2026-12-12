import unittest
from types import SimpleNamespace
from unittest.mock import patch

import waf_cache_scenarios as scenario


class CacheEvidenceTests(unittest.TestCase):
    def response(self, identity, cache_status='Souin; hit', body=b'origin response'):
        return 200, {'x-origin-id': identity, 'cache-status': cache_status}, body

    def test_hit_requires_matching_origin_identity_body_and_header(self):
        response = self.response('a')
        with patch.object(scenario, 'request', side_effect=[response, response]):
            self.assertEqual(scenario.cache_pair(None, 'host', '/cache', True), response)
        for second in (self.response('b'), self.response('a', 'Souin; fwd=uri-miss'),
                       self.response('a', body=b'changed')):
            with self.subTest(second=second), patch.object(scenario, 'request', side_effect=[response, second]):
                with self.assertRaises(AssertionError):
                    scenario.cache_pair(None, 'host', '/cache', True)

    def test_disabled_cache_requires_distinct_origin_responses(self):
        with patch.object(scenario, 'request', side_effect=[self.response('a'), self.response('b')]):
            scenario.cache_pair(None, 'host', '/cache', False)
        with patch.object(scenario, 'request', return_value=self.response('a')):
            with self.assertRaises(AssertionError):
                scenario.cache_pair(None, 'host', '/cache', False)


class RedirectOptInTests(unittest.TestCase):
    blocked = (403, {}, b'', '')
    redirect = (308, {}, b'', 'https://p/plain/x')
    hosts = {'plainhttp': 'p', 'default': 'd'}

    @staticmethod
    def origin(path):
        # Mirrors the real ORIGIN handler: echoes the request path it received.
        return (200, {'x-origin-id': 'a', 'x-origin-path': path}, b'x\norigin response ', '')

    def test_opt_in_serves_both_schemes_and_blocks_attacks_on_http(self):
        # The scenario generates a random path per run, so responses are derived
        # from the request actually made rather than a constant.
        seen = []

        def plain(h, host, path):
            seen.append((host, path))
            if host != 'p':
                return (308, {}, b'', 'https://d' + path)
            return self.blocked if path.startswith('/attack') else self.origin(path)

        with patch.object(scenario, 'request', side_effect=lambda h, host, path: self.origin(path)) as https, \
                patch.object(scenario, 'plain_request', side_effect=plain) as http:
            scenario.redirect_opt_in_checks(None, self.hosts)
        # HTTPS reaches the opted-in host with the same path plain HTTP used.
        self.assertEqual([c.args[1] for c in https.call_args_list], ['p'])
        self.assertEqual([c.args[1] for c in http.call_args_list], ['p', 'p', 'd'])
        self.assertTrue(http.call_args_list[1].args[2].startswith('/attack'))
        self.assertEqual(seen[0][1], seen[2][1])
        self.assertEqual(https.call_args_list[0].args[2], seen[0][1])

    def test_opt_in_failures(self):
        # Each case is correct except for the one behaviour it is named for, so
        # it must fail on that condition rather than on an earlier check. Every
        # response echoes the requested path, as the real origin does.
        def redirect_to(scheme, host):
            return lambda path: (308, {}, b'', f'{scheme}://{host}' + path)

        def origin(path, seen=None):
            return (200, {'x-origin-id': 'a', 'x-origin-path': seen if seen is not None else path},
                    b'x\norigin response ', '')

        blocked = lambda path: self.blocked  # noqa: E731

        cases = [
            # name, plain-HTTP response on the opt-in host, WAF response, default-host response,
            # HTTPS response on the opt-in host, expected failure message prefix
            ('http to opted-in service redirected', redirect_to('https', 'p'), blocked,
             redirect_to('https', 'd'), origin, '^http: opted-in service did not answer directly'),
            ('https to opted-in service redirected', origin, blocked,
             redirect_to('https', 'd'), redirect_to('https', 'p'), '^https: opted-in service did not answer directly'),
            ('origin saw a different path on http', lambda p: origin(p, seen='/other'), blocked,
             redirect_to('https', 'd'), origin, '^http: origin saw'),
            ('origin saw a stripped query on https', origin, blocked,
             redirect_to('https', 'd'), lambda p: origin(p, seen=p.split('?')[0]), '^https: origin saw'),
            ('waf allowed attack on plain http', origin, origin,
             redirect_to('https', 'd'), origin, '^http: WAF did not block'),
            ('default service answered plain http directly', origin, blocked,
             origin, origin, '^default service did not redirect'),
            ('default redirect copied a body', origin, blocked,
             lambda p: (308, {'x-origin-id': 'a'}, b'body', 'https://d' + p), origin, '^default service did not redirect'),
            ('default redirect changed the target', origin, blocked,
             lambda p: (308, {}, b'', 'https://d/other'), origin, '^default service did not redirect'),
        ]
        for name, on_http, on_attack, on_default, on_https, message in cases:
            def plain(h, host, path, on_http=on_http, on_attack=on_attack, on_default=on_default):
                if host != 'p':
                    return on_default(path)
                return on_attack(path) if path.startswith('/attack') else on_http(path)

            with self.subTest(name=name), \
                    patch.object(scenario, 'request', side_effect=lambda h, host, path: on_https(path)), \
                    patch.object(scenario, 'plain_request', side_effect=plain):
                with self.assertRaises(AssertionError) as raised:
                    scenario.redirect_opt_in_checks(None, self.hosts)
                # It failed on the condition under test, not an earlier check.
                self.assertRegex(str(raised.exception), message)


class WAFProbesTests(unittest.TestCase):
    """The HTTPS WAF loop in checks() must cover every WAF-enabled service,
    including the redirect opt-in one, and must let waf:false through."""

    def test_every_waf_enabled_service_is_probed_over_https(self):
        hosts = {'default': 'd', 'cacheoff': 'c', 'compressionoff': 'z', 'wafoff': 'w', 'plainhttp': 'p'}
        seen = []

        def request(h, host, path, gzip=False, **kwargs):
            # Answer each real probe the way it expects so checks() completes;
            # only the WAF loop's calls are asserted on below.
            seen.append((host, path))
            if path.startswith('/attack'):
                return (200 if host == 'w' else 403, {}, b'')
            # compressionoff must not be compressed; every other service must.
            encoding = {} if host == 'z' else {'content-encoding': 'gzip'}
            return (200, encoding, b'')

        # One fake on-disk cache entry satisfies the unrelated disk-cache assertion.
        cached = SimpleNamespace(is_file=lambda: True, stat=lambda: SimpleNamespace(st_size=1))
        with patch.object(scenario, 'redirect_opt_in_checks'), \
                patch.object(scenario, 'cache_pair'), \
                patch.object(scenario, 'request', side_effect=request), \
                patch.object(scenario.Path, 'rglob', return_value=[cached]):
            scenario.checks(FakeHost(), {'hosts': hosts})
        waf_probes = [(h, p) for h, p in seen if p.startswith('/attack')]
        # Both attack payloads against every WAF-enabled service, over HTTPS.
        for host in ('d', 'c', 'z', 'p'):
            self.assertEqual(sum(1 for h, _ in waf_probes if h == host), 2, host)
        self.assertEqual(sum(1 for h, _ in waf_probes if h == 'w'), 2, 'wafoff')
        self.assertEqual({h for h, _ in waf_probes}, set(hosts.values()))


class IPv6PrefixTests(unittest.TestCase):
    """Rotating source addresses inside one /64 must not mint fresh buckets."""

    class Host:
        def __init__(self):
            self.commands = []

        def command(self, args, **kwargs):
            self.commands.append(args)
            line = b'3: orb    inet6 fd07:b51a:cc66:0:24be:a3ff:fec9:5977/64 scope global dynamic\\       valid_lft 8500sec\n'
            return SimpleNamespace(stdout=line)

    def test_sibling_addresses_share_one_bucket(self):
        h, seen = self.Host(), []

        def request(h, host, path, retry=False, address=None):
            seen.append(address)
            if len(seen) <= 2:
                return (200, {'x-origin-client': address.strip('[]')}, b'')
            return (429, {'retry-after': '300'}, b'')

        with patch.object(scenario, 'request', side_effect=request):
            scenario.ipv6_prefix_checks(h, 'budget.vamos.localhost')
        # Two requests from one address, then one from a sibling in the /64.
        self.assertEqual(seen, ['[fd07:b51a:cc66::10]', '[fd07:b51a:cc66::10]', '[fd07:b51a:cc66::11]'])
        added = [c[4] for c in h.commands if c[:4] == ['ip', '-6', 'addr', 'add']]
        removed = [c[4] for c in h.commands if c[:4] == ['ip', '-6', 'addr', 'del']]
        self.assertEqual(added, ['fd07:b51a:cc66::10/128', 'fd07:b51a:cc66::11/128'])
        self.assertEqual(removed, added)

    def test_failures_still_remove_the_addresses(self):
        ok = (200, {'x-origin-client': 'fd07:b51a:cc66::10'}, b'')
        for name, responses, message in [
            ('sibling address got a fresh budget', [ok, ok, (200, {}, b'')], 'bypassed the rate limit'),
            ('no fresh budget to test with', [(429, {}, b''), ok, (429, {}, b'')], 'fresh IPv6 budget'),
            ('Caddy did not see the rotated source address', [(200, {'x-origin-client': '::1'}, b''), ok, (429, {}, b'')],
             'instead of'),
        ]:
            with self.subTest(name=name), patch.object(scenario, 'request', side_effect=responses):
                h = self.Host()
                with self.assertRaisesRegex(AssertionError, message):
                    scenario.ipv6_prefix_checks(h, 'budget.vamos.localhost')
                self.assertEqual(sum(c[:4] == ['ip', '-6', 'addr', 'add'] for c in h.commands),
                                 sum(c[:4] == ['ip', '-6', 'addr', 'del'] for c in h.commands))


    def test_waits_for_the_address_to_return_after_a_restart(self):
        polls = []

        def command(args, **kwargs):
            polls.append(args)
            # Two empty answers, as right after a restart, then the address.
            if len(polls) < 3:
                return SimpleNamespace(stdout=b'')
            return self.Host().command(args, **kwargs)

        with patch.object(scenario.time, 'sleep') as sleep:
            dev, net = scenario.ipv6_network(SimpleNamespace(command=command))
        self.assertEqual((dev, str(net)), ('orb', 'fd07:b51a:cc66::/64'))
        self.assertEqual((len(polls), sleep.call_count), (3, 2))

        def never(args, **kwargs):
            return SimpleNamespace(stdout=b'')

        with patch.object(scenario.time, 'sleep') as sleep, self.assertRaisesRegex(AssertionError, 'no global IPv6 address'):
            scenario.ipv6_network(SimpleNamespace(command=never))
        self.assertEqual(sleep.call_count, 29)

    def test_partial_setup_is_removed(self):
        host = self.Host()
        adds = []

        def command(args, **kwargs):
            if args[:4] == ['ip', '-6', 'addr', 'add']:
                adds.append(args[4])
                if len(adds) == 2:
                    raise RuntimeError('address already assigned')
            return self.Host.command(host, args, **kwargs)

        with patch.object(scenario, 'request') as untouched:
            with self.assertRaisesRegex(RuntimeError, 'already assigned'):
                scenario.ipv6_prefix_checks(SimpleNamespace(command=command), 'budget.vamos.localhost')
        untouched.assert_not_called()
        self.assertEqual([c[4] for c in host.commands if c[:4] == ['ip', '-6', 'addr', 'del']],
                         ['fd07:b51a:cc66::10/128'])


class FakeHost:
    """Stands in for the runner host: checks() only logs and runs read-only
    diagnostics on it."""

    def command(self, *args, **kwargs):
        return type('Result', (), {'stdout': b''})()

    def log(self, *args, **kwargs):
        pass


if __name__ == '__main__':
    unittest.main()
