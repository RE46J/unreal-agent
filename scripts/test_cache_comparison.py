import json
from pathlib import Path
import tempfile
import unittest

from cache_comparison import compare


class ComparisonTest(unittest.TestCase):
    def test_sources_and_multiline_tools(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)

            def write(name, *records):
                with (root / (name + '.session.jsonl')).open('w') as f:
                    for seq, data in enumerate(records, 1):
                        kind = 'model_response' if 'Response' in data else 'input' if 'Payload' in data else 'host_record'
                        print(json.dumps({'data': {'Item': {'Sequence': seq, 'Kind': kind, 'Data': data}}}), file=f)

            def review(value):
                return {'Kind': 'child_review', 'ChildReview': {'Handle': 'job', 'ChildID': 'child-a', 'Decision': value}}

            config = {'Kind': 'configuration', 'Configuration': {'Template': 'worker-low', 'Layer': 'lead', 'Runtime': {
                'Provider': {'provider': 'openai-codex', 'model': {'id': 'm'}}}}}
            call = {'Name': 'Bash', 'Arguments': json.dumps({'command': 'cat a\nrg foo\ngo test ./...'})}
            response = {'Response': {'Usage': {'InputTokens': 20, 'CachedInputTokens': 10, 'OutputTokens': 5},
                                     'Output': [{'Type': 'tool_call', 'Data': call}]}}
            write('main', review('reject'), review('accept'))
            write('child-a', config, {'Kind': 'runtime_selection', 'Selection': {'Provider': 'pending'}}, response)
            write('child-b', config, {'Kind': 'runtime_applied', 'Selection': {'Provider': 'opencode-go', 'Model': 'm'}},
                  {'Response': {'Usage': {'InputTokens': 9, 'CachedInputTokens': 0, 'Unknown': ['cached_input']}}})
            rows = list(compare(root, ('openai-codex', 'm', .1, 1, 8)))
            self.assertEqual(len(rows), 2)
            first, other = rows
            self.assertEqual((first['role'], first['provider'], first['model']), ('worker', 'openai-codex', 'm'))
            self.assertEqual((first['H_raw'], first['Q_task']), (.5, 51))
            self.assertEqual((first['bash'], first['read'], first['search'], first['test_build_later']), (1, 1, 1, 1))
            self.assertIsNone(other['H_raw'])
            self.assertIsNone(other['Q_task'])

            plan = {'Action': 'continue', 'Handle': 'job'}
            intent = {'ToolName': 'SubagentStart', 'Spec': {'State': {'Plan': {'Data': plan}}}}
            again = {'Payload': {'Mode': 'dispatch_operation', 'Parameters': intent}}
            write('main', review('accept'), again)
            self.assertIsNone(next(compare(root, ('openai-codex', 'm', .1, 1, 8)))['Q_task'])
            write('main', review('accept'), again, review('accept'))
            self.assertEqual(next(compare(root, ('openai-codex', 'm', .1, 1, 8)))['Q_task'], 51)
