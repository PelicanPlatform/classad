//go:build libclassad

// C++ shim exposing the reference libclassad evaluation engine to Go via a
// plain C ABI (cgo cannot call C++ directly). It parses a ClassAd, evaluates
// every top-level attribute in the ad's scope, and serializes the results into
// the canonical encoding defined in fuzz/canon/canon.go. The Go-native engine
// produces byte-compatible output, so the differential fuzzer compares the two.
//
// Built automatically by cgo (it compiles .cc files in the package with $CXX
// and links -lclassad -lstdc++; see cgo.go for the directives).

#include "shim.h"

#include "classad/classad_distribution.h"

#include <cctype>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>
#include <algorithm>

using namespace classad;

// ClassAdReconfig (from libcondor_utils) registers HTCondor's extra ClassAd
// functions -- split, splitUserName, splitSlotName, and the stringList* family
// -- which bare libclassad does not include. The classad2 Python bindings and
// the classad_eval CLI call it on startup; the shim must too, or those
// functions evaluate to error here and manufacture false divergences against
// the Go engine (which implements them). It is a plain C++ symbol (not extern
// "C") exported by libcondor_utils.
void ClassAdReconfig();

namespace {

// Append a length-prefixed string field: "<len>,<bytes>".
void putLenStr(std::string &b, const std::string &s) {
	b += std::to_string(s.size());
	b += ',';
	b += s;
}

// Render a double round-trippably (%.17g) with canonical spellings for the
// non-finite values, matching canon.formatReal on the Go side.
void putReal(std::string &b, double r) {
	if (r != r) { b += "nan"; return; }            // NaN
	if (r > 0 && r * 0.5 == r) { b += "inf"; return; }   // +inf
	if (r < 0 && r * 0.5 == r) { b += "-inf"; return; }  // -inf
	char buf[64];
	snprintf(buf, sizeof(buf), "%.17g", r);
	b += buf;
}

// Forward declaration: encode an already-evaluated Value into out, using ad as
// the scope for lazily-evaluating any nested list elements / sub-ad attributes.
void encodeValue(std::string &out, const Value &v, const ClassAd *scope, int depth);

// kMaxDepth bounds expansion of recursive / self-referential structures
// (e.g. A0 = {{A0}}, which libclassad keeps as a lazily circular list). The Go
// canonical encoder (canon.FromGoValue) uses the same limit, so both sides
// produce the same depth-truncated form for a circular value.
const int kMaxDepth = 64;

// Encode a ClassAd by evaluating each of its attributes (in its own scope),
// sorted by name, as a canonical 'C' value.
void encodeClassAd(std::string &out, const ClassAd *ad, int depth) {
	std::vector<std::string> names;
	for (auto it = ad->begin(); it != ad->end(); ++it) {
		names.push_back(it->first);
	}
	std::sort(names.begin(), names.end());

	out += 'C';
	out += std::to_string(names.size());
	out += ',';
	for (const auto &name : names) {
		Value v;
		if (!ad->EvaluateAttr(name, v)) {
			// Treat an attribute that fails to evaluate as error so the shape
			// still matches the Go side, which reports a value for every attr.
			v.SetErrorValue();
		}
		putLenStr(out, name);
		encodeValue(out, v, ad, depth + 1);
	}
}

void encodeValue(std::string &out, const Value &v, const ClassAd *scope, int depth) {
	if (depth > kMaxDepth) { out += 'E'; return; }

	bool b;
	long long i;
	double r;
	const char *s = nullptr;
	const ExprList *lst = nullptr;
	const ClassAd *sub = nullptr;
	abstime_t at;

	if (v.IsUndefinedValue()) {
		out += 'U';
	} else if (v.IsErrorValue()) {
		out += 'E';
	} else if (v.IsBooleanValue(b)) {
		out += b ? "B1" : "B0";
	} else if (v.IsIntegerValue(i)) {
		out += 'I';
		out += std::to_string(i);
		out += ';';
	} else if (v.IsRealValue(r)) {
		out += 'R';
		putReal(out, r);
		out += ';';
	} else if (v.IsRelativeTimeValue(r)) {
		out += 'G';
		putReal(out, r);
		out += ';';
	} else if (v.IsAbsoluteTimeValue(at)) {
		out += 'A';
		putReal(out, (double)at.secs);
		out += ',';
		out += std::to_string(at.offset);
		out += ';';
	} else if (v.IsStringValue(s)) {
		out += 'S';
		putLenStr(out, std::string(s ? s : ""));
	} else if (v.IsListValue(lst)) {
		// Evaluate each element in the ad's scope. The static
		// ClassAd::EvaluateExpr cannot set the parent scope, so a bare
		// attribute reference inside an element (e.g. {a0}[0]) would wrongly
		// evaluate to undefined. Reconnect the list's parent scope to the ad
		// and evaluate each element with an EvalState rooted there, matching
		// how the subscript operator resolves list elements.
		ExprList *mlst = const_cast<ExprList *>(lst);
		if (scope != nullptr) {
			mlst->SetParentScope(scope);
		}
		// Encode each element while its EvalState is alive: a value such as
		// a list produced by a projection ({}.a) is owned by the state, and
		// reading it after the state is gone crashes ({{}.lp}).
		std::string elems;
		size_t count = 0;
		for (auto it = mlst->begin(); it != mlst->end(); ++it) {
			Value ev;
			EvalState state;
			state.SetScopes(scope);
			if (*it == nullptr || !(*it)->Evaluate(state, ev)) {
				ev.SetErrorValue();
			}
			encodeValue(elems, ev, scope, depth + 1);
			count++;
		}
		out += 'L';
		out += std::to_string(count);
		out += ',';
		out += elems;
	} else if (v.IsClassAdValue(sub) && sub != nullptr) {
		encodeClassAd(out, sub, depth);
	} else {
		// Unknown / unhandled value kind.
		out += 'E';
	}
}

} // namespace

extern "C" int classad_eval_ad(const char *adStr, char **out) {
	// Register HTCondor's extra ClassAd functions once, before the first
	// evaluation (thread-safe function-local static initialization).
	static const bool reconfigured = [] { ClassAdReconfig(); return true; }();
	(void)reconfigured;

	*out = nullptr;
	try {
		ClassAdParser parser;
		ClassAd ad;
		if (!parser.ParseClassAd(adStr, ad, true)) {
			return 0;
		}
		std::string encoded;
		encodeClassAd(encoded, &ad, 0);
		*out = strdup(encoded.c_str());
		return 1;
	} catch (...) {
		if (*out) { free(*out); *out = nullptr; }
		return 0;
	}
}

// The OLD-ClassAd reference is HTCondor's own line reader, not a conversion to the bracketed
// syntax: a C++ copy of the Go parser's conversion would compare that conversion with itself.
// Reading the way a daemon reads an old ad leaves the Go parser as the thing under test.
//
// What follows is ClassAd::InsertLongFormAttrValue applied line by line, as HTCondor's old-ad text
// readers apply it: a trailing CR is dropped; a blank line, or one whose first non-blank character
// is '#', is skipped; otherwise the line is split at its first '=', the name taken without the
// spaces around it, and the rest parsed as an old-syntax expression. A line that does not read
// fails the ad.
static bool insertOldLine(ClassAd &ad, const std::string &text) {
	const char *line = text.c_str();
	while (isspace((unsigned char)*line)) ++line;
	const char *peq = strchr(line, '=');
	if (!peq) return false;
	const char *p = peq;
	while (p > line && p[-1] == ' ') --p;
	std::string attr(line, p - line);
	if (attr.empty()) return false;
	p = peq + 1;
	while (*p == ' ') ++p;
	ClassAdParser parser;
	parser.SetOldClassAd(true); // tokenizeStringOld lexing (escapes kept literal)
	ExprTree *tree = parser.ParseExpression(std::string(p));
	if (tree == nullptr) return false;
	return ad.Insert(attr, tree);
}

extern "C" int classad_eval_ad_old(const char *adStr, char **out) {
	static const bool reconfigured = [] { ClassAdReconfig(); return true; }();
	(void)reconfigured;

	*out = nullptr;
	try {
		ClassAd ad;
		std::string s(adStr ? adStr : "");
		size_t i = 0;
		while (i <= s.size()) {
			size_t nl = s.find('\n', i);
			std::string line = s.substr(i, (nl == std::string::npos ? s.size() : nl) - i);
			i = (nl == std::string::npos) ? s.size() + 1 : nl + 1;
			if (!line.empty() && line.back() == '\r') line.pop_back();
			size_t b = line.find_first_not_of(" \t");
			if (b == std::string::npos || line[b] == '#') continue;
			if (!insertOldLine(ad, line)) return 0;
		}
		std::string encoded;
		encodeClassAd(encoded, &ad, 0);
		*out = strdup(encoded.c_str());
		return 1;
	} catch (...) {
		if (*out) { free(*out); *out = nullptr; }
		return 0;
	}
}

extern "C" int classad_eval_expr(const char *exprStr, int oldSyntax, char **out) {
	static const bool reconfigured = [] { ClassAdReconfig(); return true; }();
	(void)reconfigured;

	*out = nullptr;
	try {
		ClassAdParser parser;
		parser.SetOldClassAd(oldSyntax != 0);
		ExprTree *tree = parser.ParseExpression(exprStr, true);
		if (tree == nullptr) {
			return 0;
		}
		ClassAd ad;
		tree->SetParentScope(&ad);
		Value v;
		if (!ad.EvaluateExpr(tree, v)) {
			v.SetErrorValue();
		}
		std::string encoded;
		encodeValue(encoded, v, &ad, 0);
		delete tree;
		*out = strdup(encoded.c_str());
		return 1;
	} catch (...) {
		if (*out) { free(*out); *out = nullptr; }
		return 0;
	}
}

extern "C" int classad_eval_match(const char *leftStr, const char *rightStr, const char *attr, char **out) {
	static const bool reconfigured = [] { ClassAdReconfig(); return true; }();
	(void)reconfigured;

	*out = nullptr;
	ClassAd *left = nullptr;
	ClassAd *right = nullptr;
	try {
		ClassAdParser parser;
		left = parser.ParseClassAd(leftStr, true);
		right = parser.ParseClassAd(rightStr, true);
		if (left == nullptr || right == nullptr) {
			delete left;
			delete right;
			return 0;
		}
		std::string encoded;
		{
			MatchClassAd match(left, right);
			Value v;
			if (!left->EvaluateAttr(attr, v)) {
				v.SetErrorValue();
			}
			encodeValue(encoded, v, left, 0);
			// The match ad owns what it holds; take the two ads back before it goes.
			match.RemoveLeftAd();
			match.RemoveRightAd();
		}
		delete left;
		delete right;
		*out = strdup(encoded.c_str());
		return 1;
	} catch (...) {
		if (*out) { free(*out); *out = nullptr; }
		return 0;
	}
}

extern "C" void classad_free(char *p) {
	free(p);
}
