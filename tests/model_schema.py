"""Narrow readers for structured model metadata and raw payload blocks.

These fixtures read only top-level scalar fields and payload_index references,
not arbitrary YAML documents. Full projections are tested at the Go boundary;
keeping these readers narrow avoids a Python YAML package prerequisite.
"""
import json
import re


class ModelData(str):
    """Metadata text with its ordered raw payloads; behaves like a plain string."""

    def __new__(cls, metadata, payloads):
        value = super().__new__(cls, metadata)
        value.payloads = payloads
        return value


def model_data(text, name):
    prefix, suffix = f'<{name}>\n', f'\n</{name}>'
    assert text.startswith(prefix), (name, text)
    end = text.find(suffix, len(prefix))
    assert end >= 0, (name, text)
    metadata = text[len(prefix):end]
    remaining = text[end + len(suffix):]
    payloads = []
    while remaining:
        opening = re.match(r'\n\n<<<([A-Za-z0-9_-]+):\n', remaining)
        assert opening, (name, remaining)
        header_end = remaining.find('\n>>>\n', opening.end())
        assert header_end >= 0, (name, remaining)
        start = header_end + len('\n>>>\n')
        closing = '\n<<</' + opening[1] + '>>>'
        stop = remaining.find(closing, start)
        assert stop >= 0, (name, remaining)
        # Remove only framing newlines: raw whitespace and escapes are data.
        payloads.append(remaining[start:stop])
        remaining = remaining[stop + len(closing):]
    return ModelData(metadata, payloads)


def scalar_field(data, name):
    """Read a fixture's top-level plain/JSON-quoted/literal scalar only."""
    lines = data.split('\n')
    matches = [(index, line[len(name) + 1:].strip())
               for index, line in enumerate(lines) if line.startswith(name + ':')]
    assert len(matches) == 1, (name, data)
    index, value = matches[0]
    if not value:
        # The Go projection emits references as a one-field indented mapping.
        reference = re.fullmatch(r'  payload_index: (\d+)', lines[index + 1] if index + 1 < len(lines) else '')
        assert reference, (name, data)
        assert index + 2 == len(lines) or not lines[index + 2].startswith(' '), (name, data)
        payload_index = int(reference[1])
        payloads = getattr(data, 'payloads', ())
        assert payload_index < len(payloads), (name, payload_index, data)
        return payloads[payload_index]
    if value in ('|', '|-', '|+'):
        block = []
        for line in lines[index + 1:]:
            if line and not line.startswith(' '):
                break
            block.append(line)
        nonempty = [line for line in block if line]
        indent = min(len(line) - len(line.lstrip(' ')) for line in nonempty) if nonempty else 0
        text = '\n'.join(line[indent:] for line in block)
        if value == '|-':
            return text.rstrip('\n')
        if value == '|':
            return text.rstrip('\n') + '\n'
        return text
    if value.startswith('"') or value in ('true', 'false', 'null') or re.fullmatch(r'-?\d+', value):
        return json.loads(value)
    if value.startswith("'") and value.endswith("'"):
        return value[1:-1].replace("''", "'")
    assert value and not value.startswith(('[', '{', '>', '|')), (name, value)
    return value


def successful_builtin_outputs(body):
    """Collect projected results for fixtures that only invoke successful builtins."""
    results = {}
    for item in body['input']:
        if item['type'] != 'function_call_output':
            continue
        text = item['output']
        assert isinstance(text, str) and text.strip() and not text.lstrip().startswith('{'), item
        # Invocation failures have this header, optionally preceded by warnings.
        assert not re.match(r'(?:warnings: [^\n]*\n)?ok: false(?:\n|$)', text), item
        call_id = item['call_id']
        assert call_id not in results, (call_id, body['input'])
        results[call_id] = text
    return results


def runtime_context(body):
    """Return actor/click fields used by mocks; verify baseline/update markers."""
    contexts = [item['content'][0]['text'] for item in body['input']
                if item.get('role') == 'developer'
                and item['content'][0].get('text', '').startswith('<runtime_context')]
    assert contexts, 'missing initial runtime context'
    baseline = None
    for text in contexts:
        name = 'runtime_context_update' if text.startswith('<runtime_context_update>') else 'runtime_context'
        data = model_data(text, name)
        assert not re.search(r'^(type|set):', data, re.MULTILINE), data
        if name == 'runtime_context':
            baseline = data
    assert baseline is not None, contexts
    result = {'actor': scalar_field(baseline, 'actor')}
    if re.search(r'^image_click:', baseline, re.MULTILINE):
        result['image_click'] = scalar_field(baseline, 'image_click')
    return result
