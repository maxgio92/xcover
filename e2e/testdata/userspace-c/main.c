/*
 * Userspace BPF fixture: calls the functions named on the command line and
 * no other, so a test chooses which ones are hit. Build with -O0 so every
 * function keeps a prologue the bpftime agent can hook.
 */
#include <stdio.h>
#include <string.h>

int add(int a, int b) { return a + b; }
int multiply(int a, int b) { return a * b; }
int subtract(int a, int b) { return a - b; }
int divide(int a, int b) { return b == 0 ? 0 : a / b; }

int main(int argc, char *argv[]) {
	for (int i = 1; i < argc; i++) {
		if (strcmp(argv[i], "add") == 0) {
			printf("%d\n", add(10, 20));
		} else if (strcmp(argv[i], "multiply") == 0) {
			printf("%d\n", multiply(5, 6));
		} else if (strcmp(argv[i], "subtract") == 0) {
			printf("%d\n", subtract(30, 10));
		} else if (strcmp(argv[i], "divide") == 0) {
			printf("%d\n", divide(100, 5));
		} else {
			fprintf(stderr, "unknown function %s\n", argv[i]);
			return 1;
		}
	}
	return 0;
}
