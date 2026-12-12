import unittest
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
    origin = (200, {'x-origin-id': 'a'}, b'x\norigin response ', '')
    blocked = (403, {}, b'', '')
    redirect = (308, {}, b'', 'https://p/plain/x')
    hosts = {'plainhttp': 'p', 'default': 'd'}

    def test_opt_in_serves_both_schemes_and_blocks_attacks_on_http(self):
        # The scenario generates a random path per run, so the default host's
        # redirect target is derived from the plain-HTTP request actually made.
        seen = []

        def plain(h, host, path):
            seen.append((host, path))
            if host != 'p':
                return (308, {}, b'', 'https://d' + path)
            return self.blocked if path.startswith('/attack') else self.origin

        with patch.object(scenario, 'request', return_value=self.origin) as https, \
                patch.object(scenario, 'plain_request', side_effect=plain) as http:
            scenario.redirect_opt_in_checks(None, self.hosts)
        # HTTPS reaches the opted-in host with the same path plain HTTP used.
        self.assertEqual([c.args[1] for c in https.call_args_list], ['p'])
        self.assertEqual([c.args[1] for c in http.call_args_list], ['p', 'p', 'd'])
        self.assertTrue(http.call_args_list[1].args[2].startswith('/attack'))
        self.assertEqual(seen[0][1], seen[2][1])
        self.assertEqual(https.call_args_list[0].args[2], seen[0][1])

    def test_opt_in_failures(self):
        for name, https_response, responses in [
            ('http to opted-in service redirected', self.origin, [self.redirect, self.blocked]),
            ('https to opted-in service redirected', self.redirect, [self.origin, self.blocked]),
            ('waf allowed attack on plain http', self.origin, [self.origin, self.origin]),
            ('default service answered plain http directly', self.origin,
             [self.origin, self.blocked, self.origin]),
            ('default redirect copied a body', self.origin,
             [self.origin, self.blocked, (308, {'x-origin-id': 'a'}, b'body', 'https://d/other')]),
            ('default redirect changed the target', self.origin,
             [self.origin, self.blocked, (308, {}, b'', 'https://d/other')]),
        ]:
            with self.subTest(name=name), \
                    patch.object(scenario, 'request', return_value=https_response), \
                    patch.object(scenario, 'plain_request', side_effect=responses):
                with self.assertRaises(AssertionError):
                    scenario.redirect_opt_in_checks(None, self.hosts)


if __name__ == '__main__':
    unittest.main()
