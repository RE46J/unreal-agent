"""Compare model_response rows in an offline Session copy; no prompts in output.

H_raw uses pairs of reported counts. Q_task is a scenario, not a bill: supply
weights for one provider/model at a time, in read, miss, output order. Without
weights, use the recorded OpenCode Go allowance when available.
"""

import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path
import re

from context_replay_records import LOG_SUFFIX, json_dict, session_items


# Indicators can overlap. Search the entire script, not just its first line.
PATTERNS = {
    'test_build': re.compile(r'\b(?:run-exclusive|go\s+(?:test|build|vet)|pytest|npm\s+(?:test|run)|npx|jest|make|cargo|tlc|dafny|node\s+--test)\b'),
    'read': re.compile(r'(?:^|[;&|])\s*(?:cat|sed\s+-n|head|tail|nl|wc|less)\b', re.M),
    'search': re.compile(r'(?:^|[;&|])\s*(?:grep|rg|find|ls|tree|fd)\b', re.M),
}


def tools(row, response):
    for item in response.get('Output') or []:
        if item.get('Type') != 'tool_call' or item.get('ParentCallID') or item.get('OutputLimit'):
            continue
        row['tools'] += 1
        call = item['Data']
        name, args = call.get('Name', ''), json_dict(call.get('Arguments'))
        if name in ('claude_code', 'copilot_cli'):
            name, args = args.get('tool', ''), json_dict(args.get('input'))
        if name.lower() != 'bash':
            continue
        row['bash'] += 1
        command = args.get('command')
        if not isinstance(command, str):
            row['unknown_command'] += 1
            continue
        for label, pattern in PATTERNS.items():
            if pattern.search(command):
                row[label] += 1
                if not pattern.search(command.strip().partition('\n')[0]):
                    row[label + '_later'] += 1


def usage(row, counters, weights):
    row['responses'] += 1
    unknown = counters.get('Unknown') or []
    total = counters.get('InputTokens')
    read = counters.get('CachedInputTokens')
    output = counters.get('OutputTokens')
    pair = total is not None and read is not None and 'input' not in unknown and 'cached_input' not in unknown
    if pair:
        row['input'] += total
        row['cached'] += read
    else:
        row['missing_pair'] += 1
    if output is not None and 'output' not in unknown:
        row['output'] += output
    else:
        row['missing_output'] += 1
    raw = json_dict(counters.get('Raw'))
    ttl = raw.get('cache_creation') or {}
    for key in ('ephemeral_5m_input_tokens', 'ephemeral_1h_input_tokens'):
        if ttl.get(key) is not None:
            row[key] += ttl[key]
    if weights:
        if pair and output is not None and 'output' not in unknown:
            row['q'] += weights[0] * read + weights[1] * (total - read) + weights[2] * output
        else:
            row['missing_q'] += 1
    else:
        charge = counters.get('Charge') or {}
        value = charge.get('charged') if charge.get('currency') == 'USD' else None
        if value is None:
            value = (raw.get('opencode') or {}).get('allowance')
        if value is None:
            row['missing_q'] += 1
        else:
            row['q'] += value


def compare(root, scenario=None):
    groups = defaultdict(list)
    for path in sorted(root.rglob('*' + LOG_SUFFIX)):
        groups[path.name.removesuffix(LOG_SUFFIX)].append(path)
    rows, reviews, sessions = defaultdict(Counter), {}, defaultdict(set)
    for sid, paths in groups.items():
        role, provider, model = 'unknown' if sid.startswith('child-') else 'main', '', ''
        # A continuation reopens the same handle. Its previous acceptance
        # must not count until the parent reviews the new result.
        reviewed = {}
        for item in session_items(paths):
            data = item['Data']
            if item['Kind'] in ('input', 'tool_call_status'):
                if item['Kind'] == 'input':
                    payload = json_dict(data.get('Payload'))
                    if payload.get('Mode') != 'dispatch_operation':
                        continue
                    intent = payload['Parameters']
                    operations = [intent['Spec']] if intent['ToolName'] == 'SubagentStart' else []
                else:
                    operations = [op for op in data.get('Operations') or []
                                  if op.get('Status') == 'ready' and op.get('ToolName') == 'SubagentStart']
                for op in operations:
                    plan = op['State']['Plan']['Data']
                    if plan.get('Action') == 'continue' and plan['Handle'] in reviewed:
                        reviews.pop(reviewed[plan['Handle']], None)
            elif item['Kind'] == 'host_record':
                if data['Kind'] == 'configuration':
                    cfg = data['Configuration']
                    role = cfg.get('Template') or role
                    if role.startswith('worker-'):
                        role = 'worker'
                    while 'Runtime' in cfg:
                        cfg = cfg['Runtime']
                    route = cfg.get('Provider') or {}
                    provider, model = route.get('provider'), (route.get('model') or {}).get('id')
                elif data['Kind'] == 'runtime_applied':
                    selected = data['Selection']
                    provider, model = selected['Provider'], selected['Model']
                elif data['Kind'] == 'child_review':
                    review = data['ChildReview']
                    reviewed[review['Handle']] = review['ChildID']
                    reviews[review['ChildID']] = review['Decision']
            elif item['Kind'] == 'model_response':
                response = data['Response']
                counters = response.get('Usage') or {}
                route = response.get('Provider') or counters.get('Provider') or provider or 'unknown'
                name = response.get('Model') or (response.get('Generation') or {}).get('Model') or model or 'unknown'
                key = role, route, name
                sessions[sid].add(key)
                weights = scenario[2:] if scenario and scenario[:2] == (route, name) else None
                usage(rows[key], counters, weights)
                tools(rows[key], response)
    for sid, keys in sessions.items():
        for key in keys:
            rows[key]['sessions'] += 1
            if len(keys) != 1:
                rows[key]['mixed_sessions'] += 1
            elif reviews.get(sid) == 'accept':
                rows[key]['accepted'] += 1
    for (role, route, model), row in sorted(rows.items()):
        weighted = scenario and scenario[:2] == (route, model)
        accepted = row['accepted']
        q = None if not accepted or row['missing_q'] or row['mixed_sessions'] else row['q'] / accepted
        yield dict(role=role, provider=route, model=model, **row,
                   H_raw=row['cached'] / row['input'] if row['input'] else None,
                   Q_task=q, unit='weighted tokens' if weighted else 'reported USD')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('copy', type=Path)
    parser.add_argument('--scenario', nargs=5, metavar=('PROVIDER', 'MODEL', 'READ', 'MISS', 'OUTPUT'))
    args = parser.parse_args()
    scenario = None
    if args.scenario:
        provider, model, *weights = args.scenario
        scenario = (provider, model, *map(float, weights))
    for row in compare(args.copy, scenario):
        print(json.dumps(row, sort_keys=True))
