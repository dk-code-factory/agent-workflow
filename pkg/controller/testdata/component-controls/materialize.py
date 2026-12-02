# MIT; copied from cf-workflows skill_installation.py at
# 574bab6acc6e23e0421b6544a43e37b4eeec4995. See ../cross-entry/LICENSE.
# Only the existing declarative recipe interpreter is retained here; graph
# topology comes from the original captured skill-specialization.yaml.
import copy
import json
import re
import sys

def _lookup(values, name):
    value = values
    for part in name.split('.'):
        value = value[part]
    return value


def _literal(node, values):
    """Expand only data placeholders; templates contain no executable expressions."""
    if isinstance(node, dict):
        if set(node) == {'$value'}:
            return copy.deepcopy(_lookup(values, node['$value']))
        if set(node) == {'$each'}:
            spec = node['$each']
            return [_literal(spec['value'], {**values, spec['as']: item})
                    for item in _lookup(values, spec['source'])]
        if set(node) == {'$join'}:
            spec = node['$join']
            return spec['separator'].join(_literal(spec['items'], values))
        return {_literal(key, values): _literal(value, values) for key, value in node.items()}
    if isinstance(node, list):
        return [_literal(value, values) for value in node]
    if isinstance(node, str):
        def substitute(match):
            value = _lookup(values, match.group(1))
            if not isinstance(value, str):
                raise ValueError('materialization text placeholder requires a literal string')
            return value
        return re.sub(r'@@([A-Za-z_][A-Za-z0-9_.]*)@@', substitute, node)
    return node


def _materialize(documents, operations, values):
    """Apply checked-in declarative field substitutions; never define graph topology."""
    changed = set()
    for operation in operations:
        if 'for_each' in operation:
            for item in _lookup(values, operation['for_each']):
                changed.update(_materialize(documents, operation['operations'],
                                           {**values, operation['as']: item}))
            continue
        patch = _literal(operation, values)
        target = documents[patch['document']]
        for part in patch['path'][:-1]:
            target = target[part]
        key = patch['path'][-1]
        if patch['action'] == 'set':
            target[key] = patch['value']
        elif patch['action'] == 'append':
            target[key].append(patch['value'])
        else:
            raise ValueError('unsupported supplied-skill materialization action')
        changed.add(patch['document'])
    return changed


data = json.load(sys.stdin)
values = data['values']
values['forwarding'] = data['recipe']['forwarding']
changed = _materialize(data['documents'], data['recipe']['operations'], values)
role = _literal(data['recipe']['role'], data['role_values'])
json.dump({'documents': {name: data['documents'][name] for name in sorted(changed)}, 'role': role}, sys.stdout, sort_keys=True)
